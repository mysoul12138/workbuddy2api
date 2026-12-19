package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"workbuddy2api/internal/auth"
)

var reUUIDv4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestDeriveAccountDeviceIDStableAndUnique(t *testing.T) {
	id1a := DeriveAccountDeviceID("acct-1")
	id1b := DeriveAccountDeviceID("acct-1")
	id2 := DeriveAccountDeviceID("acct-2")

	if !reUUIDv4.MatchString(id1a) {
		t.Fatalf("device id %q is not UUIDv4-shaped", id1a)
	}
	if id1a != id1b {
		t.Fatalf("same uid produced different device ids: %q vs %q", id1a, id1b)
	}
	if id1a == id2 {
		t.Fatalf("different uids collided on device id %q", id1a)
	}
	if n1, n2 := DeriveAccountDeviceName("acct-1"), DeriveAccountDeviceName("acct-2"); n1 == n2 {
		t.Fatalf("different uids collided on device name %q", n1)
	}
}

func TestRefreshHeadersMatchesOfficial5132(t *testing.T) {
	var gotBody string
	var gotHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHdr = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"at2","refreshToken":"rt2","expiresIn":3600}}`)
	}))
	defer srv.Close()

	c := New()
	c.ChatBaseCN = srv.URL
	c.DeviceToken = "tok-xyz"
	a := &auth.Auth{UID: "u1", AccessToken: "at1", RefreshToken: "rt1", Domain: "www.codebuddy.cn", EnterpriseID: "ent1"}

	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if gotBody != "{}" {
		t.Errorf("refresh body = %q want %q", gotBody, "{}")
	}
	for hdr, want := range map[string]string{
		"X-Auth-Refresh-Source": "plugin",
		"X-Domain":              "www.codebuddy.cn",
		"X-Enterprise-Id":       "ent1",
		"X-Device-Token":        "tok-xyz",
		"X-Refresh-Token":       "rt1",
	} {
		if got := gotHdr.Get(hdr); got != want {
			t.Errorf("%s = %q want %q", hdr, got, want)
		}
	}
	if !reTraceparent.MatchString(gotHdr.Get("traceparent")) {
		t.Errorf("traceparent = %q invalid", gotHdr.Get("traceparent"))
	}
	if !reB3.MatchString(gotHdr.Get("b3")) {
		t.Errorf("b3 = %q invalid", gotHdr.Get("b3"))
	}
}

func TestSessionReportAndHeartbeatAndAccounts(t *testing.T) {
	var seenReportHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/sessions/report":
			seenReportHdr = r.Header.Clone()
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{}`)
		case "/v2/plugin/auth/sessions/heartbeat":
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"next_heartbeat_seconds":3567}`)
		case "/v2/plugin/accounts":
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"code":0,"data":{"accounts":[{"uid":"u1","nickname":"nick","type":"personal","lastLogin":true}]}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	c := New()
	c.ChatBaseCN = srv.URL
	a := &auth.Auth{UID: "u1", AccessToken: "at1", Domain: "www.codebuddy.cn"}

	accepted, err := c.SessionReport(context.Background(), a, "dev-123", "MacBook-abc")
	if err != nil || !accepted {
		t.Fatalf("SessionReport: accepted=%v err=%v", accepted, err)
	}
	if seenReportHdr.Get("X-Device-Id") != "dev-123" || seenReportHdr.Get("X-Channel-Device-Id") != "dev-123" {
		t.Errorf("device id headers mismatch: %v", seenReportHdr)
	}
	if seenReportHdr.Get("X-Device-Name") != "MacBook-abc" {
		t.Errorf("X-Device-Name = %q", seenReportHdr.Get("X-Device-Name"))
	}

	nextSec, err := c.SessionHeartbeat(context.Background(), a)
	if err != nil || nextSec != 3567 {
		t.Fatalf("SessionHeartbeat: next=%d err=%v", nextSec, err)
	}

	accts, err := c.FetchAccounts(context.Background(), a)
	if err != nil || len(accts) != 1 || accts[0].UID != "u1" {
		t.Fatalf("FetchAccounts: accts=%+v err=%v", accts, err)
	}
}
