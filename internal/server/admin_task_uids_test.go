package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"workbuddy2api/internal/auth"
)

// ?uids= 是运维采样入口：只想验证刷新链路时，不该被迫给整池轮换 refreshToken
// （每次轮换都会让旧 RT 作废，多动一个号就多一分风险）。

func TestParseUIDFilter(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"   ", nil},
		{"u1", []string{"u1"}},
		{"u1,u2", []string{"u1", "u2"}},
		{" u1 , u2 , ", []string{"u1", "u2"}},
		{",,,", nil},
	}
	for _, c := range cases {
		if got := parseUIDFilter(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseUIDFilter(%q) = %v want %v", c.in, got, c.want)
		}
	}
}

func TestAdminKeepalivePassesUIDFilter(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1"})
	fake := &fakeTaskRunner{}
	h := NewHandler(Config{Pool: p, APIKey: "k", AdminEnabled: true, Tasks: fake})

	req := httptest.NewRequest("POST", "/admin/tasks/keepalive/run?uids=u1,%20u2%20", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code=%d want 202 body=%s", rec.Code, rec.Body.String())
	}
	fake.waitCalls(t, 1)

	fake.mu.Lock()
	got := append([]string(nil), fake.lastUIDs...)
	fake.mu.Unlock()
	if !reflect.DeepEqual(got, []string{"u1", "u2"}) {
		t.Fatalf("uids 没传到 runner: %v", got)
	}
}

func TestAdminKeepaliveWithoutUIDFilterMeansWholePool(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "u1"})
	fake := &fakeTaskRunner{}
	h := NewHandler(Config{Pool: p, APIKey: "k", AdminEnabled: true, Tasks: fake})

	req := httptest.NewRequest("POST", "/admin/tasks/keepalive/run", nil)
	req.Header.Set("Authorization", "Bearer k")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code=%d want 202", rec.Code)
	}
	fake.waitCalls(t, 1)

	fake.mu.Lock()
	got := fake.lastUIDs
	fake.mu.Unlock()
	if got != nil {
		t.Fatalf("不带 ?uids= 时必须传 nil（全池），实得 %v", got)
	}
}
