// Package presence 复刻官方 WorkBuddy.app 5.13.2 的 SessionPresenceService：
//   - 启动 / 新账号入池后先做一次 /v2/plugin/auth/sessions/report（按 device+account 落盘幂等）；
//   - 随后按服务端返回的 next_heartbeat_seconds 周期调 /v2/plugin/auth/sessions/heartbeat；
//   - 404/501 退避 30m；一般错误指数退避 30s→300s；401 暂停该号直到 accessToken 更新。
//   - 风控连坐暂停（pool.RiskHold）期间跳过所有出站心跳。
//
// 设计：单协程 + 最早到期优先调度（避免 N 个账号各开一个 goroutine），
// 同时每 30s 与 pool.List() 对齐一次，自动接纳新增/复活账号。
package presence

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/logfmt"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/upstream"
)

const (
	// 对齐官方 5.13.2 main/connector-harness-marketplace.js 常量：
	// os=10, ss=3600, cs=5e3, ls=500, us=3e4, ds=3e5, fs=18e5。
	minInterval       = 10 * time.Second
	maxInterval       = 3600 * time.Second
	defaultInterval   = 30 * time.Second
	maxBackoff        = 300 * time.Second
	unsupportedDelay  = 1800 * time.Second
	restoreBaseDelay  = 5 * time.Second
	accountStagger    = 3 * time.Second
	syncPollInterval  = 30 * time.Second
	riskHoldWaitDelay = 60 * time.Second
)

// UpstreamClient 是本包所需的最小上游接口（*upstream.Client 直接满足，单测可注入假实现）。
type UpstreamClient interface {
	SessionReport(ctx context.Context, a *auth.Auth, deviceID, deviceName string) (bool, error)
	SessionHeartbeat(ctx context.Context, a *auth.Auth) (int, error)
}

// Config 构造参数。
type Config struct {
	Pool       *pool.Pool
	Upstream   UpstreamClient
	MarkerFile string // 已完成 sessions/report 的按账号指纹账本；空 = 纯内存
	// 可选时钟/延迟覆盖（仅单测使用；零值走官方默认）。
	RestoreDelay time.Duration
	Stagger      time.Duration
	SyncInterval time.Duration
	Now          func() time.Time
}

// AccountStatus 单账号心跳只读快照（供 /status 透出）。
type AccountStatus struct {
	UID               string    `json:"uid"`
	Nickname          string    `json:"nickname,omitempty"`
	DeviceID          string    `json:"device_id"`
	Reported          bool      `json:"reported"`
	Paused            bool      `json:"paused,omitempty"`
	Failures          int       `json:"failures,omitempty"`
	LastHeartbeatAt   time.Time `json:"last_heartbeat_at,omitempty"`
	LastError         string    `json:"last_error,omitempty"`
	NextHeartbeatAt   time.Time `json:"next_heartbeat_at,omitempty"`
	NextIntervalSec   int       `json:"next_interval_sec,omitempty"`
}

type accountState struct {
	uid             string
	nickname        string
	deviceID        string
	deviceName      string
	accessToken     string
	stopped         bool
	failures        int
	nextDue         time.Time
	lastHeartbeatAt time.Time
	lastError       string
	nextIntervalSec int
}

// Service 会话在线心跳调度器。
type Service struct {
	pool         *pool.Pool
	up           UpstreamClient
	markerFile   string
	restoreDelay time.Duration
	stagger      time.Duration
	syncInterval time.Duration
	nowFn        func() time.Time

	mu      sync.Mutex
	states  map[string]*accountState
	markers map[string]string // uid -> reported fingerprint
}

// New 创建 Service 并加载已有的 device_reports 账本（缺失或损坏时安全回落为空）。
func New(cfg Config) *Service {
	restoreDelay := cfg.RestoreDelay
	if restoreDelay <= 0 {
		restoreDelay = restoreBaseDelay
	}
	stagger := cfg.Stagger
	if stagger < 0 {
		stagger = 0
	} else if stagger == 0 && cfg.RestoreDelay == 0 {
		stagger = accountStagger
	}
	syncInterval := cfg.SyncInterval
	if syncInterval <= 0 {
		syncInterval = syncPollInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &Service{
		pool:         cfg.Pool,
		up:           cfg.Upstream,
		markerFile:   cfg.MarkerFile,
		restoreDelay: restoreDelay,
		stagger:      stagger,
		syncInterval: syncInterval,
		nowFn:        nowFn,
		states:       make(map[string]*accountState),
		markers:      make(map[string]string),
	}
	s.loadMarkers()
	return s
}

func (s *Service) loadMarkers() {
	if s.markerFile == "" {
		return
	}
	raw, err := os.ReadFile(s.markerFile)
	if err != nil {
		return
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Printf("WARN: [presence] parse %s failed: %v (starting empty)", s.markerFile, err)
		return
	}
	s.markers = m
}

func (s *Service) saveMarkersLocked() {
	if s.markerFile == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.markerFile), 0o755); err != nil {
		log.Printf("WARN: [presence] mkdir %s: %v", filepath.Dir(s.markerFile), err)
		return
	}
	raw, err := json.MarshalIndent(s.markers, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp := s.markerFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		log.Printf("WARN: [presence] write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, s.markerFile); err != nil {
		log.Printf("WARN: [presence] rename %s: %v", s.markerFile, err)
	}
}

func reportFingerprint(deviceID, deviceName, uid, enterpriseID string) string {
	return strings.TrimSpace(deviceID) + "\x1f" +
		strings.TrimSpace(deviceName) + "\x1f" +
		uid + "\x1f" +
		enterpriseID
}

// ClampInterval 对齐官方 clampIntervalMs：未提供或 <=0 回落 30s，其余钳制在 [10s, 3600s]。
func ClampInterval(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultInterval
	}
	d := time.Duration(seconds) * time.Second
	if d < minInterval {
		return minInterval
	}
	if d > maxInterval {
		return maxInterval
	}
	return d
}

// BackoffDuration 对齐官方 min(300s, 30s * 2^min(failures-1, 4))。
func BackoffDuration(failures int) time.Duration {
	if failures <= 0 {
		return defaultInterval
	}
	exp := failures - 1
	if exp > 4 {
		exp = 4
	}
	d := defaultInterval << uint(exp)
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

// Run 启动单协程心跳调度，阻塞直到 ctx 取消。
func (s *Service) Run(ctx context.Context) {
	if s.pool == nil || s.up == nil {
		<-ctx.Done()
		return
	}
	s.syncAccounts(s.nowFn())
	for {
		now := s.nowFn()
		nextUID, wait := s.nextWake(now)
		if wait <= 0 && nextUID != "" {
			s.tickOne(ctx, nextUID)
			continue
		}
		if wait > s.syncInterval || wait <= 0 {
			wait = s.syncInterval
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			s.syncAccounts(s.nowFn())
		}
	}
}

// syncAccounts 与 pool.List() 对齐：剔除已删/禁用/无 token 账号，新增或 token 变更账号重置退避并排期。
func (s *Service) syncAccounts(now time.Time) {
	statuses := s.pool.List()
	alive := make(map[string]struct{}, len(statuses))

	s.mu.Lock()
	defer s.mu.Unlock()

	newIdx := 0
	for _, st := range statuses {
		if st.Disabled {
			continue
		}
		a := s.pool.AuthByUID(st.UID)
		if a == nil {
			continue
		}
		at := strings.TrimSpace(a.AccessTokenValue())
		if at == "" {
			continue
		}
		alive[st.UID] = struct{}{}
		cur, exists := s.states[st.UID]
		if !exists {
			s.states[st.UID] = &accountState{
				uid:         st.UID,
				nickname:    st.Nickname,
				deviceID:    upstream.DeriveAccountDeviceID(st.UID),
				deviceName:  upstream.DeriveAccountDeviceName(st.UID),
				accessToken: at,
				nextDue:     now.Add(s.restoreDelay + time.Duration(newIdx)*s.stagger),
			}
			newIdx++
			continue
		}
		cur.nickname = st.Nickname
		if cur.accessToken != at {
			// 重登/换票/续期后 accessToken 已变：解除暂停、清零失败计数并尽快恢复心跳。
			cur.accessToken = at
			cur.stopped = false
			cur.failures = 0
			cur.lastError = ""
			cur.nextDue = now.Add(s.restoreDelay + time.Duration(newIdx)*s.stagger)
			newIdx++
		}
	}
	for uid := range s.states {
		if _, ok := alive[uid]; !ok {
			delete(s.states, uid)
		}
	}
}

func (s *Service) nextWake(now time.Time) (string, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var earliestUID string
	var earliest time.Time
	for uid, st := range s.states {
		if st.stopped {
			continue
		}
		if earliest.IsZero() || st.nextDue.Before(earliest) {
			earliest = st.nextDue
			earliestUID = uid
		}
	}
	if earliestUID == "" {
		return "", s.syncInterval
	}
	return earliestUID, earliest.Sub(now)
}

func (s *Service) tickOne(ctx context.Context, uid string) {
	if ctx.Err() != nil {
		return
	}
	if until, reason := s.pool.RiskHold(); !until.IsZero() {
		log.Printf("WARN: [presence] 风控连坐暂停中（至 %s，%s），跳过心跳", until.Format("15:04:05"), reason)
		s.mu.Lock()
		if st, ok := s.states[uid]; ok {
			st.nextDue = s.nowFn().Add(riskHoldWaitDelay)
		}
		s.mu.Unlock()
		return
	}

	a := s.pool.AuthByUID(uid)
	if a == nil || strings.TrimSpace(a.AccessTokenValue()) == "" {
		s.syncAccounts(s.nowFn())
		return
	}
	s.mu.Lock()
	st, ok := s.states[uid]
	if !ok || st.stopped {
		s.mu.Unlock()
		return
	}
	devID := st.deviceID
	devName := st.deviceName
	tokAtStart := strings.TrimSpace(a.AccessTokenValue())
	fp := reportFingerprint(devID, devName, uid, a.EnterpriseID)
	needReport := s.markers[uid] != fp
	s.mu.Unlock()

	if needReport {
		accepted, err := s.up.SessionReport(ctx, a, devID, devName)
		if err == nil && accepted {
			s.mu.Lock()
			s.markers[uid] = fp
			s.saveMarkersLocked()
			s.mu.Unlock()
			log.Printf("[presence] report ok %s device=%s", logfmt.Label(uid, a.Nickname), devID[:8])
		} else if err != nil {
			// 对齐官方：report 失败不阻断后续 heartbeat（仍尝试 heartbeat，若 401 由 heartbeat 统一暂停）。
			log.Printf("WARN: [presence] report %s: %v", logfmt.Label(uid, a.Nickname), err)
		}
	}

	if ctx.Err() != nil {
		return
	}
	nextSec, err := s.up.SessionHeartbeat(ctx, a)
	now := s.nowFn()

	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok = s.states[uid]
	if !ok || st.accessToken != tokAtStart {
		// 心跳期间账号已删或已换新 token，丢弃本次旧结果。
		return
	}
	if err != nil {
		var ue *upstream.Error
		if errors.As(err, &ue) {
			if ue.Status == 401 {
				st.stopped = true
				st.lastError = "401 unauthorized (paused until token changes)"
				log.Printf("WARN: [presence] heartbeat %s 401 — paused until token changes", logfmt.Label(uid, a.Nickname))
				return
			}
			if ue.Status == 404 || ue.Status == 501 {
				st.lastError = ue.Error()
				st.nextDue = now.Add(unsupportedDelay)
				st.nextIntervalSec = int(unsupportedDelay / time.Second)
				log.Printf("WARN: [presence] heartbeat %s http %d — backoff %s", logfmt.Label(uid, a.Nickname), ue.Status, unsupportedDelay)
				return
			}
		}
		st.failures++
		wait := BackoffDuration(st.failures)
		st.lastError = err.Error()
		st.nextDue = now.Add(wait)
		st.nextIntervalSec = int(wait / time.Second)
		log.Printf("WARN: [presence] heartbeat %s fail#%d (retry in %s): %v", logfmt.Label(uid, a.Nickname), st.failures, wait, err)
		return
	}

	interval := ClampInterval(nextSec)
	st.failures = 0
	st.lastError = ""
	st.lastHeartbeatAt = now
	st.nextDue = now.Add(interval)
	st.nextIntervalSec = int(interval / time.Second)
}

// Snapshot 返回全部受管账号的只读心跳状态快照（按 UID 排序）。
func (s *Service) Snapshot() []AccountStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AccountStatus, 0, len(s.states))
	for _, st := range s.states {
		_, reported := s.markers[st.uid]
		out = append(out, AccountStatus{
			UID:             st.uid,
			Nickname:        st.nickname,
			DeviceID:        st.deviceID,
			Reported:        reported,
			Paused:          st.stopped,
			Failures:        st.failures,
			LastHeartbeatAt: st.lastHeartbeatAt,
			LastError:       st.lastError,
			NextHeartbeatAt: st.nextDue,
			NextIntervalSec: st.nextIntervalSec,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UID < out[j].UID })
	return out
}
