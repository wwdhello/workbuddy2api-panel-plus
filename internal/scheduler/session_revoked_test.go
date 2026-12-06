package scheduler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/pool"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// revokedServer 返回一个对所有请求都回 APISIX 吊销页（401 + WWW-Authenticate:
// error=invalid_token）的上游。
func revokedServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("WWW-Authenticate", `Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked, please login again"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`<html><head><title>401 Authorization Required</title></head><body><h1>401 Authorization Required</h1><hr><center>openresty</center></body></html>`))
	}))
}

// TestKeepaliveCountsRevokedAsSessionGone keepalive 撞吊销页必须入账（连续计数）：
// 此前它落 ErrClient 只打日志，账号既不被处理又继续被选中。
func TestKeepaliveCountsRevokedAsSessionGone(t *testing.T) {
	srv := revokedServer()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	s.RunKeepaliveNow()
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 1 次吊销不应禁用: %+v", st)
	}
	s.RunKeepaliveNow()
	s.RunKeepaliveNow()
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("连续 3 次吊销应禁用: %+v", st)
	}
	if st.DisabledReason != "upstream 401 session revoked (re-login required)" {
		t.Errorf("disabled_reason=%q 未标明 revoked", st.DisabledReason)
	}
}

// TestBalanceRefreshCountsRevokedAsSessionGone 余额刷新撞吊销页同样必须入账——
// 这正是面板上「查询失败：upstream client (http 401)…」的现场，此前只打日志不入账。
func TestBalanceRefreshCountsRevokedAsSessionGone(t *testing.T) {
	srv := revokedServer()
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	s.RunBalanceRefreshNow()
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("第 1 次吊销不应禁用: %+v", st)
	}
	s.RunBalanceRefreshNow()
	s.RunBalanceRefreshNow()
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("连续 3 次吊销应禁用: %+v", st)
	}
}

// TestKeepaliveProxy401DoesNotDisable 代理 401（无 Bearer error=invalid_token）不得
// 被当成会话吊销——真实网络故障不能被伪装成登录问题并误罚健康号。
func TestKeepaliveProxy401DoesNotDisable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="nginx"`)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("401 Unauthorized"))
	}))
	defer srv.Close()

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 9999999999})
	up := &upstream.Client{HTTP: srv.Client(), ChatBaseCN: srv.URL, BillingBaseCN: srv.URL}
	s := New(Config{Pool: p, Upstream: up})

	for i := 0; i < 5; i++ {
		s.RunKeepaliveNow()
	}
	if st, _ := p.Status("u1"); st.Disabled {
		t.Fatalf("代理 401 不应禁用账号: %+v", st)
	}
}
