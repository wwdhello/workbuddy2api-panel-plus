// refresh 失败审计行（item ②）与 rtJTI / refreshErrCode 的回归测试。
package upstream

import (
	"bytes"
	"encoding/base64"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// makeRT 造一个 JWT 形态的 refresh token（不签名，仅用于观测）。
func makeRT(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc([]byte(payload)) + ".sig"
}

func TestRTJTIExtractsPrefix(t *testing.T) {
	rt := makeRT(`{"jti":"abcdef0123456789ffff","sub":"u1"}`)
	if got := rtJTI(rt); got != "abcdef012345" {
		t.Fatalf("rtJTI=%q want abcdef012345", got)
	}
}

func TestRTJTIShortJTIReturnedAsIs(t *testing.T) {
	rt := makeRT(`{"jti":"short"}`)
	if got := rtJTI(rt); got != "short" {
		t.Fatalf("rtJTI=%q want short", got)
	}
}

func TestRTJTINonJWTReturnsEmpty(t *testing.T) {
	for name, rt := range map[string]string{
		"不透明 token":   "opaque-refresh-token-value",
		"空串":          "",
		"两段":          "a.b",
		"四段":          "a.b.c.d",
		"非 base64 载荷": "hdr.!!!!.sig",
		"载荷非 JSON":    "hdr." + base64.RawURLEncoding.EncodeToString([]byte("not json")) + ".sig",
		"无 jti 字段":    makeRT(`{"sub":"u1"}`),
	} {
		if got := rtJTI(rt); got != "" {
			t.Errorf("%s: rtJTI(%q)=%q want \"\"", name, rt, got)
		}
	}
}

func TestRefreshErrCode(t *testing.T) {
	if got := refreshErrCode(&Error{Kind: ErrSessionDead, Status: 401}); got != "session_dead" {
		t.Errorf("code=%q want session_dead", got)
	}
	if got := refreshErrCode(&Error{Kind: ErrSessionRevoked, Status: 401}); got != "session_revoked" {
		t.Errorf("code=%q want session_revoked", got)
	}
	if got := refreshErrCode(io.ErrUnexpectedEOF); got != "transport" {
		t.Errorf("code=%q want transport", got)
	}
}

// TestRefreshFailureLogsAuditLine refresh 失败必须打出可聚合的审计行：
// 含 acct / ts / rt_jti / code，且**绝不得出现 RT 原文**（它是可换 access token 的凭据）。
func TestRefreshFailureLogsAuditLine(t *testing.T) {
	const secret = "SUPER-SECRET-RT-DO-NOT-LOG"
	rt := makeRT(`{"jti":"0123456789abcdefzzzz"}`)
	if rtJTI(rt) != "0123456789ab" {
		t.Fatalf("precondition: rtJTI=%q", rtJTI(rt))
	}

	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })

	c := testClient(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 401,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":12153,"msg":"Offline user session not found"}`)),
		}, nil
	})
	a := &auth.Auth{UID: "uid-audit", Nickname: "n", AccessToken: "at", RefreshToken: rt, ExpiresAt: 1}
	if err := c.RefreshToken(a); err == nil {
		t.Fatal("want refresh error")
	}

	out := buf.String()
	for _, want := range []string{"refresh_failed", "acct=", "ts=", "rt_jti=0123456789ab", "code=session_dead"} {
		if !strings.Contains(out, want) {
			t.Errorf("审计行缺 %q:\n%s", want, out)
		}
	}
	// 安全门：RT 原文不得进日志（也不得进全文任意一部分）。
	if strings.Contains(out, secret) || strings.Contains(out, rt) || strings.Contains(out, rt[:20]) {
		t.Errorf("审计行泄露了 RT 原文:\n%s", out)
	}
}
