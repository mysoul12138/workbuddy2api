// refresh_flight.go refresh 的按账号 single-flight + 磁盘回读兜底。
//
// 为什么需要：WorkBuddy 的 refreshToken 是**一次性轮换**的（refresh 响应里
// accessToken 与 refreshToken 一起 rotate）。同一账号两次并发刷新会把同一个 RT
// 送两遍，第二条必被上游判重放 → 12153 invalid_grant: refresh token revoked →
// 整条会话链作废，只能人工重新登录（社区 workbuddy2api-panel#215、
// workbuddy-manager#515/#516、cpa-workbuddy-plugin#5 同一结论）。
//
// 本网关的刷新来源有五处：scheduler 保活（三处）、handler 临期续期、
// admin 手动刷新、cmd/signin 独立进程。前四处共享同一个 *Client，
// 用本文件的 single-flight 串行化；cmd/signin 是独立进程，靠 adoptDiskToken
// 在刷新前、以及撞 12153 之后回读磁盘，把另一进程轮换出的新 RT 采纳过来。
package upstream

import (
	"errors"
	"log"
	"os"
	"strings"

	"workbuddy2api/internal/auth"
)

// refreshFlight 一次在途的 refresh。done 关闭时 err 已写好
// （关闭前赋值，等待方 <-done 后再读构成 happens-before）。
type refreshFlight struct {
	done chan struct{}
	err  error
}

// refreshFlightKey single-flight 的分组键：优先 auth 文件路径（跨进程同一账号
// 是同一个文件），退化为 UID（未落盘的手搓账号）。
func refreshFlightKey(a *auth.Auth) string {
	if a == nil {
		return ""
	}
	if a.FilePath != "" {
		return a.FilePath
	}
	return a.UID
}

// RefreshToken 刷新 access token；成功时更新 a 的字段，调用方负责 SaveAtomic。
//
// 相比 refreshTokenOnce 多了两层保护（见文件头）：
//  1. 刷新前先 adoptDiskToken——磁盘上的 RT 若已被别的进程轮换，采纳后再刷，
//     避免拿旧 RT 去撞 12153；
//  2. 撞 12153（ErrSessionDead）时再回读一次磁盘，若确实变了就重试一次
//     （只重试一次，防止死循环）。
func (c *Client) RefreshToken(a *auth.Auth) error {
	c.adoptDiskToken(a)
	err := c.refreshSingleFlight(a)
	if err == nil || !isSessionDeadErr(err) {
		return err
	}
	if !c.adoptDiskToken(a) {
		return err
	}
	log.Printf("WARN: [upstream] refresh %s 撞 12153，磁盘 token 已被另一进程轮换，采纳后重试一次", authLabel(a))
	if err2 := c.refreshSingleFlight(a); err2 != nil {
		return err2
	}
	return nil
}

// refreshSingleFlight 同账号同进程内只允许一个刷新在途，其余等待并复用结果。
func (c *Client) refreshSingleFlight(a *auth.Auth) error {
	key := refreshFlightKey(a)
	if key == "" {
		return c.refreshTokenOnce(a)
	}
	c.refreshMu.Lock()
	if c.refreshFlights == nil {
		c.refreshFlights = make(map[string]*refreshFlight)
	}
	if f, ok := c.refreshFlights[key]; ok {
		c.refreshMu.Unlock()
		<-f.done
		return f.err
	}
	f := &refreshFlight{done: make(chan struct{})}
	c.refreshFlights[key] = f
	c.refreshMu.Unlock()

	err := c.refreshTokenOnce(a)
	f.err = err
	close(f.done)

	c.refreshMu.Lock()
	delete(c.refreshFlights, key)
	c.refreshMu.Unlock()
	return err
}

// adoptDiskToken 回读 auth 文件，把磁盘上更新的凭证采纳进内存 a。
// 返回是否真的采纳（磁盘 refreshToken 非空且与内存不同）。
func (c *Client) adoptDiskToken(a *auth.Auth) bool {
	if a == nil || a.FilePath == "" {
		return false
	}
	raw, err := os.ReadFile(a.FilePath)
	if err != nil {
		return false
	}
	parsed, err := auth.Parse(raw)
	if err != nil || strings.TrimSpace(parsed.RefreshToken) == "" {
		return false
	}
	a.Lock()
	defer a.Unlock()
	if parsed.RefreshToken == a.RefreshToken {
		return false
	}
	if parsed.AccessToken != "" {
		a.AccessToken = parsed.AccessToken
	}
	if parsed.RefreshToken != "" {
		a.RefreshToken = parsed.RefreshToken
	}
	if parsed.ExpiresAt > 0 {
		a.ExpiresAt = parsed.ExpiresAt
	}
	if parsed.Domain != "" {
		a.Domain = parsed.Domain
	}
	return true
}

// isSessionDeadErr 判断是否为 12153 这类「会话已死」的上游错误。
func isSessionDeadErr(err error) bool {
	var ue *Error
	if errors.As(err, &ue) {
		return ue.Kind == ErrSessionDead
	}
	return false
}

// authLabel 日志用账号标签（昵称 + uid 前 8 位），与 server 日志的
// acct=昵称(uid) 形态对齐。
func authLabel(a *auth.Auth) string {
	if a == nil {
		return "-"
	}
	uid := a.UID
	if len(uid) > 8 {
		uid = uid[:8]
	}
	if a.Nickname == "" {
		return "(" + uid + ")"
	}
	return a.Nickname + "(" + uid + ")"
}
