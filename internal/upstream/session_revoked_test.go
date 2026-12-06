package upstream

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestIsSessionRevoked 覆盖吊销页判定的边界：只有「401 + Bearer + error=invalid_token
// / expired_token」算吊销；缺头、非 Bearer、其它错误码、非 401 一律 false。
func TestIsSessionRevoked(t *testing.T) {
	const apisix = `Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked, please login again"`
	cases := []struct {
		name   string
		status int
		header http.Header
		want   bool
	}{
		{"apisix 吊销页", 401, http.Header{"Www-Authenticate": {apisix}}, true},
		{"expired_token", 401, http.Header{"Www-Authenticate": {`Bearer error="expired_token"`}}, true},
		{"无引号写法", 401, http.Header{"Www-Authenticate": {`Bearer error=invalid_token`}}, true},
		{"带空格写法", 401, http.Header{"Www-Authenticate": {`Bearer error = "invalid_token"`}}, true},
		{"大小写不敏感", 401, http.Header{"Www-Authenticate": {`BEARER ERROR="INVALID_TOKEN"`}}, true},
		// 以下必须为 false：误判会把「网络/代理故障」伪装成「该重登」。
		{"无头", 401, http.Header{}, false},
		{"nil 头", 401, nil, false},
		{"代理 401（Basic）", 401, http.Header{"Www-Authenticate": {`Basic realm="nginx"`}}, false},
		{"Bearer 但无 error 参数", 401, http.Header{"Www-Authenticate": {`Bearer realm="copilot"`}}, false},
		{"其它错误码", 401, http.Header{"Www-Authenticate": {`Bearer error="insufficient_scope"`}}, false},
		// 子串陷阱：error_description 里出现 invalid_token 不算命中（正则取 error= 的值）。
		{"仅 description 含 invalid_token", 401, http.Header{"Www-Authenticate": {`Bearer error_description="invalid_token detected"`}}, false},
		// 错误码必须是完整值，不能被前缀命中。
		{"错误码为前缀变体", 401, http.Header{"Www-Authenticate": {`Bearer error="invalid_token_expired"`}}, false},
		{"403 不判吊销", 403, http.Header{"Www-Authenticate": {apisix}}, false},
		{"500 不判吊销", 500, http.Header{"Www-Authenticate": {apisix}}, false},
		{"200 不判吊销", 200, http.Header{"Www-Authenticate": {apisix}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSessionRevoked(tc.status, tc.header); got != tc.want {
				t.Fatalf("IsSessionRevoked(%d, %v) = %v want %v", tc.status, tc.header, got, tc.want)
			}
		})
	}
}

// TestClassifyBodyOnlyNeverRevoked Classify 只看 body，看不到吊销头——必须仍落
// ErrClient（回归保护：别把 header 判定塞进 Classify 签名，那会改所有调用点）。
func TestClassifyBodyOnlyNeverRevoked(t *testing.T) {
	const body = `<html><head><title>401 Authorization Required</title></head><body><h1>401 Authorization Required</h1><hr><center>openresty</center></body></html>`
	if got := Classify(401, body); got != ErrClient {
		t.Fatalf("Classify(401, apisix page) = %v want ErrClient", got)
	}
}

// TestDoJSONSessionRevoked doJSON 必须把吊销页归为 ErrSessionRevoked（而非 ErrClient），
// 且 Msg 仍带 body 片段供运维看原文。
func TestDoJSONSessionRevoked(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header: http.Header{
				"Content-Type":     {"text/html"},
				"Www-Authenticate": {`Bearer realm="copilot", error="invalid_token", error_description="Session has been revoked, please login again"`},
				"Server":           {"APISIX/3.9.1"},
			},
			Body: io.NopCloser(strings.NewReader(`<html><body><h1>401 Authorization Required</h1><center>openresty</center></body></html>`)),
		}, nil
	})
	req, err := http.NewRequest(http.MethodPost, "https://chat.example/v2/billing/meter/get-user-resource", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.doJSON(req)
	var ue *Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *Error, got %v", err)
	}
	if ue.Kind != ErrSessionRevoked {
		t.Fatalf("kind = %v want session_revoked", ue.Kind)
	}
	if ue.Status != 401 {
		t.Errorf("status = %d want 401", ue.Status)
	}
	if !strings.Contains(ue.Msg, "401 Authorization Required") {
		t.Errorf("Msg 应保留上游原文片段, got %q", ue.Msg)
	}
}

// TestDoJSONProxy401StaysClient 反向保护：代理/网关 401（Basic 或无头）不得被判吊销，
// 否则真实网络故障会被伪装成登录问题并导致误罚健康号。
func TestDoJSONProxy401StaysClient(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header:     http.Header{"Www-Authenticate": {`Basic realm="nginx"`}},
			Body:       io.NopCloser(strings.NewReader(`401 Unauthorized`)),
		}, nil
	})
	req, _ := http.NewRequest(http.MethodPost, "https://chat.example/x", nil)
	_, err := c.doJSON(req)
	var ue *Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *Error, got %v", err)
	}
	if ue.Kind == ErrSessionRevoked {
		t.Fatalf("代理 401 不应判吊销, got %v", ue.Kind)
	}
}

// TestChatStreamSessionRevoked chat 流 ≥400 路径同样必须识别吊销头。
func TestChatStreamSessionRevoked(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header: http.Header{
				"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`},
			},
			Body: io.NopCloser(strings.NewReader(`<html>401 Authorization Required</html>`)),
		}, nil
	})
	a := &auth.Auth{UID: "u1", AccessToken: "at"}
	_, status, raw, err := c.ChatStream(a, []byte(`{"model":"m","messages":[]}`), "", ChatMeta{})
	if status != 401 {
		t.Fatalf("status = %d want 401", status)
	}
	if len(raw) == 0 {
		t.Error("respBody 应原样返回（错误透传语义）")
	}
	var ue *Error
	if !errors.As(err, &ue) {
		t.Fatalf("want *Error, got %v", err)
	}
	if ue.Kind != ErrSessionRevoked {
		t.Fatalf("kind = %v want session_revoked", ue.Kind)
	}
}

// TestRefreshTokenSingleFlightPerAccount 同一账号并发 refresh 只打一次上游：上游对
// refreshToken 反重放，第二发带已消费的 RT 会撞 12153 并把整条 RT 链作废（账号只能
// 人工重登）。无单飞时本用例会看到 hits>1 且集中报 12153。
func TestRefreshTokenSingleFlightPerAccount(t *testing.T) {
	var hits, inFlight, maxInFlight int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&hits, 1)
		n := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&maxInFlight)
			if n <= old || atomic.CompareAndSwapInt32(&maxInFlight, old, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond) // 拉长窗口：无单飞时 8 个调用必然并发
		atomic.AddInt32(&inFlight, -1)
		return jsonResp(200, `{"code":0,"msg":"ok","data":{"accessToken":"at1","refreshToken":"rt1","expiresIn":3600}}`), nil
	})
	a := &auth.Auth{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1}

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.RefreshToken(a)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("upstream refresh hits = %d, want 1 (single-flight)", got)
	}
	if got := atomic.LoadInt32(&maxInFlight); got != 1 {
		t.Errorf("max concurrent refresh = %d, want 1", got)
	}
	if a.AccessToken != "at1" || a.RefreshToken != "rt1" {
		t.Errorf("tokens not updated: at=%q rt=%q", a.AccessToken, a.RefreshToken)
	}
}

// TestRefreshTokenSingleFlightIsPerAccount 单飞按账号隔离：不同 UID 并行刷新，不被
// 同一把锁串行化（否则 keepalive 全量刷新会退化成串行慢刷）。
func TestRefreshTokenSingleFlightIsPerAccount(t *testing.T) {
	var inFlight, maxInFlight int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&maxInFlight)
			if n <= old || atomic.CompareAndSwapInt32(&maxInFlight, old, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inFlight, -1)
		return jsonResp(200, `{"code":0,"data":{"accessToken":"at1","refreshToken":"rt1","expiresIn":3600}}`), nil
	})
	accounts := []*auth.Auth{
		{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1},
		{UID: "uid-b", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1},
		{UID: "uid-c", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1},
	}
	var wg sync.WaitGroup
	for _, a := range accounts {
		wg.Add(1)
		go func(a *auth.Auth) {
			defer wg.Done()
			if err := c.RefreshToken(a); err != nil {
				t.Errorf("refresh %s: %v", a.UID, err)
			}
		}(a)
	}
	wg.Wait()
	if got := atomic.LoadInt32(&maxInFlight); got < 2 {
		t.Errorf("max concurrent refresh across accounts = %d, want >= 2 (per-account single-flight)", got)
	}
}

// TestRefreshAdoptsNewerDiskTokenAfterSessionDead 跨进程兜底：内存 RT 已被上游判
// 12153，但磁盘 auth 文件已被另一进程（如 signin 工具）rotate 过时，采纳磁盘 token
// 重试一次即可自救，而不是直接把账号判死。
func TestRefreshAdoptsNewerDiskTokenAfterSessionDead(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "uid-a.json")
	disk := `{"auth":{"accessToken":"at-disk","refreshToken":"rt-disk","expiresAt":1999999999,"domain":"copilot.tencent.com","realm":"cn"},"account":{"uid":"uid-a"}}`
	if err := os.WriteFile(fp, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seen []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		rt := r.Header.Get("X-Refresh-Token")
		mu.Lock()
		seen = append(seen, rt)
		mu.Unlock()
		if rt != "rt-disk" {
			return &http.Response{
				StatusCode: 401,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":12153,"msg":"refresh token is invalid"}`)),
			}, nil
		}
		return jsonResp(200, `{"code":0,"data":{"accessToken":"at2","refreshToken":"rt2","expiresIn":3600}}`), nil
	})
	a := &auth.Auth{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1, FilePath: fp}

	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("refresh should recover from disk token: %v", err)
	}
	if a.RefreshToken != "rt2" || a.AccessToken != "at2" {
		t.Errorf("tokens not updated after retry: at=%q rt=%q", a.AccessToken, a.RefreshToken)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "rt0" || seen[1] != "rt-disk" {
		t.Errorf("refresh attempts = %v, want [rt0 rt-disk]", seen)
	}
}

// TestRefreshAdoptsNewerDiskTokenAfterRevoked 吊销页（401 invalid_token）同样走磁盘
// 兜底：这是「刚登录没多久又要重登」最常见的现场——server 与 signin/桌面端共用同一份
// auth 文件，RT 被对方 rotate 后本进程拿的就是已被吊销的那条。
func TestRefreshAdoptsNewerDiskTokenAfterRevoked(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "uid-a.json")
	disk := `{"auth":{"accessToken":"at-disk","refreshToken":"rt-disk","expiresAt":1999999999,"domain":"copilot.tencent.com","realm":"cn"},"account":{"uid":"uid-a"}}`
	if err := os.WriteFile(fp, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		rt := r.Header.Get("X-Refresh-Token")
		mu.Lock()
		seen = append(seen, rt)
		mu.Unlock()
		if rt != "rt-disk" {
			return &http.Response{
				StatusCode: 401,
				Header: http.Header{
					"Content-Type":     {"text/html"},
					"Www-Authenticate": {`Bearer error="invalid_token", error_description="Session has been revoked, please login again"`},
				},
				Body: io.NopCloser(strings.NewReader(`<html>401 Authorization Required</html>`)),
			}, nil
		}
		return jsonResp(200, `{"code":0,"data":{"accessToken":"at2","refreshToken":"rt2","expiresIn":3600}}`), nil
	})
	a := &auth.Auth{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1, FilePath: fp}

	if err := c.RefreshToken(a); err != nil {
		t.Fatalf("refresh should recover from disk token: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "rt0" || seen[1] != "rt-disk" {
		t.Errorf("refresh attempts = %v, want [rt0 rt-disk]", seen)
	}
}

// TestRefreshDoesNotRetryWhenDiskTokenUnchanged 兜底不改变失败语义：磁盘 RT 与内存
// 一致（无跨进程刷新）时，12153 原样返回，不会无限重试打上游。
func TestRefreshDoesNotRetryWhenDiskTokenUnchanged(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "uid-a.json")
	disk := `{"auth":{"accessToken":"at0","refreshToken":"rt0","expiresAt":1,"domain":"copilot.tencent.com","realm":"cn"},"account":{"uid":"uid-a"}}`
	if err := os.WriteFile(fp, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&hits, 1)
		return &http.Response{
			StatusCode: 401,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":12153,"msg":"refresh token is invalid"}`)),
		}, nil
	})
	a := &auth.Auth{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1, FilePath: fp}

	err := c.RefreshToken(a)
	if err == nil {
		t.Fatal("want error")
	}
	if !isSessionGone(err) {
		t.Errorf("want session gone (12153), got %v", err)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("refresh attempts = %d, want 1 (no retry when disk token unchanged)", got)
	}
}

// TestRefreshNoDiskFallbackForOtherErrors 只有「会话/RT 失效」才查磁盘兜底：其它错误
// （如 429/5xx）不得多读一次文件、多打一次上游。
func TestRefreshNoDiskFallbackForOtherErrors(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "uid-a.json")
	disk := `{"auth":{"accessToken":"at-disk","refreshToken":"rt-disk","expiresAt":1999999999,"domain":"copilot.tencent.com","realm":"cn"},"account":{"uid":"uid-a"}}`
	if err := os.WriteFile(fp, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}
	var hits int32
	c := testClient(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&hits, 1)
		return &http.Response{
			StatusCode: 500,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":500,"msg":"internal error"}`)),
		}, nil
	})
	a := &auth.Auth{UID: "uid-a", AccessToken: "at0", RefreshToken: "rt0", ExpiresAt: 1, FilePath: fp}

	if err := c.RefreshToken(a); err == nil {
		t.Fatal("want error")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("refresh attempts = %d, want 1 (no disk fallback for non-session errors)", got)
	}
}
