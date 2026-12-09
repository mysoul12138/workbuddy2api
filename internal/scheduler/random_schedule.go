package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"time"
)

type scheduledAccountKey struct{}

// accountGap adds jitter to the original minimum pacing, only on scheduled
// traversals. Manual calls and a zero range keep their existing behavior.
func (s *Scheduler) accountGap(ctx context.Context, base time.Duration) time.Duration {
	if ctx.Value(scheduledAccountKey{}) != true || s.cfg.AccountDelayMaxSeconds <= 0 {
		return base
	}
	lo, hi := s.cfg.AccountDelayMinSeconds, s.cfg.AccountDelayMaxSeconds
	if lo < 0 || hi < lo || hi > 600 {
		return base
	}
	seconds := lo + rand.Intn(hi-lo+1)
	return base + time.Duration(seconds)*time.Second
}

// accountGapDur 返回排程遍历时账号之间应插的随机间隔（0 = 不插）。
// 与 accountGap 的区别：不依赖 ctx 标记、直接看 trigger——供没有 ctx 参数的遍历
// （runKeepalive）使用。手动触发与零区间（max<=0）都返回 0，保持原有手感。
func (s *Scheduler) accountGapDur(trigger string) time.Duration {
	if trigger == triggerManual || s.cfg.AccountDelayMaxSeconds <= 0 {
		return 0
	}
	lo, hi := s.cfg.AccountDelayMinSeconds, s.cfg.AccountDelayMaxSeconds
	if lo < 0 || hi < lo || hi > 600 {
		return 0
	}
	return time.Duration(lo+rand.Intn(hi-lo+1)) * time.Second
}

func (s *Scheduler) accountScriptArgs(ctx context.Context, args []string) []string {
	if ctx.Value(scheduledAccountKey{}) != true || s.cfg.AccountDelayMaxSeconds <= 0 {
		return args
	}
	return append(args, "--account-delay-min", fmt.Sprint(s.cfg.AccountDelayMinSeconds),
		"--account-delay-max", fmt.Sprint(s.cfg.AccountDelayMaxSeconds))
}

// scheduledSlot derives a daily random offset from a stable private seed. The
// same slot keeps its time after a restart, while each date, hour, task kind and
// deployment gets its own draw. There is no mutable random state to lose.
func (s *Scheduler) scheduledSlot(day time.Time, hour int, kind taskKind) time.Time {
	at := time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, day.Location())
	minutes := s.cfg.RandomDelayMinutes
	if minutes <= 0 {
		return at
	}
	// Keep every draw inside its original hour and natural day. At 60 minutes
	// the last possible offset is 59:59, avoiding overlap with the next slot.
	if minutes > 60 {
		minutes = 60
	}
	seconds := minutes * 60
	if seconds >= 3600 {
		seconds = 3599
	}
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%d", s.cfg.RandomDelaySeed,
		at.Format("2006-01-02"), hour, kind)
	digest := sha256.Sum256([]byte(identity))
	offset := binary.BigEndian.Uint64(digest[:8]) % uint64(seconds+1)
	return at.Add(time.Duration(offset) * time.Second)
}
