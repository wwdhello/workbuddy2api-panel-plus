package upstream

import (
	"net/http"
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestAccountStableHeadersConsistentAcrossRoutes 覆盖 issue #514：同一账号在
// chat/billing/refresh 三条出站路径必须携带完全相同的 X-Machine-ID / X-Session-ID。
// billing 曾未注入这两个头，导致同一 token 在 chat 是设备完整客户端、在 billing
// 却是无设备身份的裸 Bearer。
func TestAccountStableHeadersConsistentAcrossRoutes(t *testing.T) {
	a := &auth.Auth{
		AccessToken:  "at",
		RefreshToken: "rt",
		UID:          "stable-uid-123",
	}
	c := &Client{}
	routes := []struct {
		name  string
		apply func(*http.Request)
	}{
		{"chat", func(req *http.Request) { c.ChatHeaders(req, a, "", ChatMeta{}) }},
		{"billing", func(req *http.Request) { c.BillingHeaders(req, a) }},
		{"refresh", func(req *http.Request) { c.RefreshHeaders(req, a) }},
	}

	var wantMachine, wantSession string
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "https://example.invalid/test", nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			route.apply(req)
			machine := req.Header.Get("X-Machine-ID")
			session := req.Header.Get("X-Session-ID")
			if machine == "" || session == "" {
				t.Fatalf("device headers missing: X-Machine-ID=%q X-Session-ID=%q", machine, session)
			}
			if wantMachine == "" {
				wantMachine, wantSession = machine, session
				return
			}
			if machine != wantMachine || session != wantSession {
				t.Fatalf("device headers differ from chat: machine=%q want=%q session=%q want=%q", machine, wantMachine, session, wantSession)
			}
		})
	}
}
