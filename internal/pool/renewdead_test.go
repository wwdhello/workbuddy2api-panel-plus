// renew_dead 预警与 access token 剩余寿命（item ①）的回归测试。
package pool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

func TestTokenRemainingCountdown(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	st, ok := p.Status("u1")
	if !ok {
		t.Fatal("no status")
	}
	if st.TokenState != TokenStateOK {
		t.Errorf("token_state=%q want ok", st.TokenState)
	}
	if st.TokenRemainingSec < 3500 || st.TokenRemainingSec > 3600 {
		t.Errorf("token_remaining_sec=%d want ~3600", st.TokenRemainingSec)
	}
	if st.TokenExpiresAt.IsZero() {
		t.Error("token_expires_at should be set")
	}
}

func TestTokenStateExpiringWithinWindow(t *testing.T) {
	p := New("")
	// 剩余 2 分钟：已进提前刷新窗口（< TokenExpiringWindow）。
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(2 * time.Minute).Unix()})
	st, _ := p.Status("u1")
	if st.TokenState != TokenStateExpiring {
		t.Errorf("token_state=%q want expiring", st.TokenState)
	}
}

func TestTokenRemainingClampedWhenExpired(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(-time.Hour).Unix()})
	st, _ := p.Status("u1")
	if st.TokenRemainingSec != 0 {
		t.Errorf("token_remaining_sec=%d want 0 (clamped)", st.TokenRemainingSec)
	}
	if st.TokenState != TokenStateExpiring {
		t.Errorf("token_state=%q want expiring", st.TokenState)
	}
}

func TestTokenStateUnknownWithoutExpiresAt(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	st, _ := p.Status("u1")
	if st.TokenState != TokenStateUnknown {
		t.Errorf("token_state=%q want unknown", st.TokenState)
	}
	if st.TokenRemainingSec != 0 {
		t.Errorf("token_remaining_sec=%d want 0", st.TokenRemainingSec)
	}
}

func TestNoteRenewDeadSetsFlagWithoutDisabling(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.NoteRenewDead("u1", "session_dead")
	st, _ := p.Status("u1")
	if !st.RenewDead {
		t.Fatal("renew_dead should be set")
	}
	if st.RenewDeadReason != "session_dead" {
		t.Errorf("renew_dead_reason=%q", st.RenewDeadReason)
	}
	// 预警不禁用：选号行为零回归。
	if st.Disabled {
		t.Error("renew_dead must not disable the account")
	}
	if p.Pick() == nil {
		t.Error("renew_dead must not remove account from selection")
	}
	// 存活足够时 token_state 以 renew_dead 为准（剩余再长也没用）。
	if st.TokenState != TokenStateRenewDead {
		t.Errorf("token_state=%q want renew_dead", st.TokenState)
	}
}

func TestClearSessionDeadClearsRenewDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.NoteRenewDead("u1", "session_dead")
	p.ClearSessionDead("u1") // refresh 成功：预警一并清
	if st, _ := p.Status("u1"); st.RenewDead || st.RenewDeadReason != "" {
		t.Fatalf("refresh 成功后 renew_dead 应清: %+v", st)
	}
}

func TestNoteSuccessClearsRenewDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.NoteRenewDead("u1", "session_revoked")
	p.NoteSuccess("u1")
	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatal("chat 成功后 renew_dead 应清")
	}
}

func TestReviveClearsRenewDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.NoteRenewDead("u1", "session_dead")
	if !p.Revive("u1") {
		t.Fatal("revive should succeed")
	}
	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatal("人工复活后 renew_dead 应清")
	}
}

func TestNoteSessionGoneThresholdSetsRenewDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1", ExpiresAt: time.Now().Add(time.Hour).Unix()})
	p.NoteSessionDead("u1")
	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatal("未达阈值不应置 renew_dead（单次可能误判）")
	}
	p.NoteSessionDead("u1")
	if !p.NoteSessionDead("u1") {
		t.Fatal("第 3 次应禁用")
	}
	st, _ := p.Status("u1")
	if !st.RenewDead || st.RenewDeadReason != sessionDeadReason {
		t.Fatalf("达阈值后应置 renew_dead: %+v", st)
	}
}

func TestRenewDeadPersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteRenewDead("u1", "session_dead")
	p.Flush()

	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"renew_dead"`) {
		t.Fatalf("state.json 缺少 renew_dead:\n%s", raw)
	}

	p2 := New(fp)
	p2.Add(&auth.Auth{UID: "u1"})
	st, _ := p2.Status("u1")
	if !st.RenewDead || st.RenewDeadReason != "session_dead" {
		t.Fatalf("重启后 renew_dead 丢失: %+v", st)
	}
	// 清零同样落盘：重启后不残留旧标记。
	p2.ClearRenewDead("u1")
	p2.Flush()
	p3 := New(fp)
	p3.Add(&auth.Auth{UID: "u1"})
	if st, _ := p3.Status("u1"); st.RenewDead {
		t.Fatalf("清零后重启仍残留 renew_dead: %+v", st)
	}
}

func TestLegacyStateFileWithoutRenewDead(t *testing.T) {
	dir := t.TempDir()
	fp := filepath.Join(dir, "state.json")
	if err := os.WriteFile(fp, []byte(`{"accounts":{"u1":{"credits":100}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(fp)
	p.Add(&auth.Auth{UID: "u1"})
	if st, _ := p.Status("u1"); st.RenewDead {
		t.Fatal("旧 state.json 应默认 renew_dead=false")
	}
}
