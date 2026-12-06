package pool

import (
	"testing"

	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
)

// TestNoteSessionRevokedSharesCounterWithDead 吊销页与 12153 共用连续计数：
// 两种死法合计够 3 次即判死（若各自计数，会出现「各 2 次、账号永不死」的漏判）。
func TestNoteSessionRevokedSharesCounterWithDead(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	if p.NoteSessionDead("u1") {
		t.Fatal("第 1 次（12153）不应禁用")
	}
	if p.NoteSessionRevoked("u1") {
		t.Fatal("第 2 次（吊销）不应禁用")
	}
	if !p.NoteSessionRevoked("u1") {
		t.Fatal("第 3 次（吊销）应禁用")
	}
	st, _ := p.Status("u1")
	if !st.Disabled {
		t.Fatalf("应已禁用: %+v", st)
	}
	if st.Reason != sessionRevokedReason {
		t.Errorf("reason=%q want %q（死法标签应以来源为准）", st.Reason, sessionRevokedReason)
	}
}

// TestNoteSessionDeadKeepsOwnReason 12153 达阈值时 reason 仍是 12153（不被吊销标签覆盖）。
func TestNoteSessionDeadKeepsOwnReason(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteSessionRevoked("u1")
	p.NoteSessionRevoked("u1")
	if !p.NoteSessionDead("u1") {
		t.Fatal("第 3 次（12153）应禁用")
	}
	st, _ := p.Status("u1")
	if st.Reason != sessionDeadReason {
		t.Errorf("reason=%q want %q", st.Reason, sessionDeadReason)
	}
}

// TestClearSessionDeadResetsRevokedCount 成功（refresh/chat 成功）清计数后，
// 吊销计数也从 1 重新开始——不会因为历史累计而提前判死。
func TestClearSessionDeadResetsRevokedCount(t *testing.T) {
	p := New("")
	p.Add(&auth.Auth{UID: "u1"})
	p.NoteSessionRevoked("u1")
	p.NoteSessionRevoked("u1")
	p.ClearSessionDead("u1")
	if p.NoteSessionRevoked("u1") {
		t.Fatal("清计数后第 1 次不应禁用")
	}
	if p.NoteSessionRevoked("u1") {
		t.Fatal("清计数后第 2 次不应禁用")
	}
	if !p.NoteSessionRevoked("u1") {
		t.Fatal("清计数后第 3 次应禁用")
	}
}

// TestNoteSessionRevokedUnknownUID 未知 uid 为空操作，返回 false。
func TestNoteSessionRevokedUnknownUID(t *testing.T) {
	p := New("")
	if p.NoteSessionRevoked("nope") {
		t.Fatal("未知 uid 不应返回 true")
	}
}
