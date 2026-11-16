package apikeys

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 本文件覆盖「余额上限（配额）」的口径：
//   - 0 = 不限额（零回归），>0 才可能耗尽；
//   - 剩余 = 上限 - 已消费，超支时钳到 0（不显示负数）；
//   - 充值 = 调高上限（已消费额不动），不限额的密钥不会被顺手加上限；
//   - 老 apikeys.json（无 credit_limit 字段）读出来必须是「不限额」。

// TestCreditLimitZeroMeansUnlimited 缺省 0 = 不限额：任何时候都不算耗尽。
// 这是零回归的底线——升级前签发的密钥全都没有这个字段。
func TestCreditLimitZeroMeansUnlimited(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.Create("不限", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if k.CreditLimit != 0 {
		t.Fatalf("default CreditLimit = %v, want 0", k.CreditLimit)
	}
	if !k.Unlimited() || k.Exhausted() {
		t.Fatalf("zero limit must mean unlimited: unlimited=%v exhausted=%v", k.Unlimited(), k.Exhausted())
	}
	if !math.IsInf(k.Remaining(), 1) {
		t.Fatalf("unlimited Remaining = %v, want +Inf", k.Remaining())
	}

	// 花掉一大笔也依然不限额。
	s.Record(k.ID, Delta{Realm: "cn", Model: "m", PromptTokens: 1e6, TotalTokens: 1e6})
	got, _ := s.Get(k.ID)
	if got.Exhausted() || !got.Unlimited() {
		t.Fatalf("unlimited key must never be exhausted: %+v", got)
	}
}

// TestCreditLimitExhausts 上限 >0 时按「已消费金额」判定耗尽，且不越界为负数。
func TestCreditLimitExhausts(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWith(Spec{
		Name: "限额",
		// 输入价 1 / 1M token → 每次灌 1M prompt token 正好花 1，便于精确构造。
		PriceRules:  []PriceRule{{Model: "", PromptPer1M: 1}},
		CreditLimit: 2,
	})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	if k.CreditLimit != 2 {
		t.Fatalf("CreditLimit = %v, want 2", k.CreditLimit)
	}

	spend := func(tokens int64) Key {
		s.Record(k.ID, Delta{Realm: "cn", Model: "m", PromptTokens: tokens, TotalTokens: tokens})
		cur, _ := s.Get(k.ID)
		return cur
	}

	// 花 1.0 / 上限 2.0 → 还剩 1.0，未耗尽。
	cur := spend(1_000_000)
	if math.Abs(cur.BilledCredit-1) > 1e-9 {
		t.Fatalf("BilledCredit = %v, want 1", cur.BilledCredit)
	}
	if cur.Exhausted() {
		t.Fatalf("should not be exhausted yet: %+v", cur)
	}
	if math.Abs(cur.Remaining()-1) > 1e-9 {
		t.Fatalf("Remaining = %v, want 1", cur.Remaining())
	}

	// 再花 1.0 → 正好用尽（等于上限也算耗尽：余额到 0 就不能再调）。
	cur = spend(1_000_000)
	if !cur.Exhausted() {
		t.Fatalf("spent == limit must be exhausted: %+v", cur)
	}
	if cur.Remaining() != 0 {
		t.Fatalf("Remaining at limit = %v, want 0", cur.Remaining())
	}

	// 超支：剩余钳到 0，不返回负数（负数在界面上只会像记账坏了）。
	cur = spend(1_000_000)
	if !cur.Exhausted() {
		t.Fatalf("over-spent must stay exhausted: %+v", cur)
	}
	if cur.Remaining() != 0 {
		t.Fatalf("Remaining over limit = %v, want 0 (clamped)", cur.Remaining())
	}
	if cur.BilledCredit <= cur.CreditLimit {
		t.Fatalf("BilledCredit %v should exceed limit %v in this case", cur.BilledCredit, cur.CreditLimit)
	}
}

// TestCreditLimitNoPriceRulesNeverSpends 没有计费规则时金额恒 0，余额永不消耗。
//
// 这不是 bug 而是刻意的口径：没有价格就没有金额。用例把它钉住，避免将来有人
// 「顺手」改成按上游积分扣减，而让面板上「余额」与「金额」两列对不上。
func TestCreditLimitNoPriceRulesNeverSpends(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWith(Spec{Name: "无价目表", CreditLimit: 0.001})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	for i := 0; i < 5; i++ {
		s.Record(k.ID, Delta{Realm: "cn", Model: "m", PromptTokens: 1e6, TotalTokens: 1e6})
	}
	cur, _ := s.Get(k.ID)
	if cur.BilledCredit != 0 {
		t.Fatalf("no price rules must not bill: %+v", cur)
	}
	if cur.Exhausted() {
		t.Fatalf("without price rules the quota can never run out: %+v", cur)
	}
}

// TestSetCreditLimitAndTopUp 改上限 / 充值：都是「改上限」，已消费额不动。
func TestSetCreditLimitAndTopUp(t *testing.T) {
	s, path := newTestStore(t)
	k, _, err := s.CreateWith(Spec{
		Name:        "充值",
		PriceRules:  []PriceRule{{Model: "", PerRequest: 1}},
		CreditLimit: 1,
	})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	s.Record(k.ID, Delta{Realm: "cn", Model: "m"})
	cur, _ := s.Get(k.ID)
	if !cur.Exhausted() {
		t.Fatalf("1 request at PerRequest=1 should exhaust limit=1: %+v", cur)
	}

	// 充值 5：上限变 6，已消费仍是 1，因此恢复可用。
	if err := s.TopUp(k.ID, 5); err != nil {
		t.Fatalf("TopUp: %v", err)
	}
	cur, _ = s.Get(k.ID)
	if cur.CreditLimit != 6 {
		t.Fatalf("CreditLimit after topup = %v, want 6", cur.CreditLimit)
	}
	if cur.BilledCredit != 1 {
		t.Fatalf("topup must not change spent, got %v", cur.BilledCredit)
	}
	if cur.Exhausted() {
		t.Fatalf("after topup should be usable again: %+v", cur)
	}

	// 充值非法值：忽略（不报错、不改值）。
	for _, bad := range []float64{0, -3, math.NaN(), math.Inf(1)} {
		if err := s.TopUp(k.ID, bad); err != nil {
			t.Fatalf("TopUp(%v) should be a no-op, got %v", bad, err)
		}
	}
	cur, _ = s.Get(k.ID)
	if cur.CreditLimit != 6 {
		t.Fatalf("invalid topup changed limit to %v", cur.CreditLimit)
	}

	// 直接改上限：0 = 取消限额；负数 / NaN 同样归 0。
	if err := s.SetCreditLimit(k.ID, 0); err != nil {
		t.Fatalf("SetCreditLimit(0): %v", err)
	}
	cur, _ = s.Get(k.ID)
	if !cur.Unlimited() {
		t.Fatalf("limit 0 should mean unlimited: %+v", cur)
	}
	if err := s.SetCreditLimit(k.ID, -5); err != nil {
		t.Fatalf("SetCreditLimit(-5): %v", err)
	}
	if cur, _ = s.Get(k.ID); cur.CreditLimit != 0 {
		t.Fatalf("negative limit must clamp to 0, got %v", cur.CreditLimit)
	}
	if err := s.SetCreditLimit(k.ID, math.NaN()); err != nil {
		t.Fatalf("SetCreditLimit(NaN): %v", err)
	}
	if cur, _ = s.Get(k.ID); cur.CreditLimit != 0 {
		t.Fatalf("NaN limit must clamp to 0, got %v", cur.CreditLimit)
	}

	// 未知 id：报 ErrUnknown（面板据此 404）。
	if err := s.SetCreditLimit("k_nope", 1); err != ErrUnknown {
		t.Fatalf("SetCreditLimit unknown id = %v, want ErrUnknown", err)
	}
	if err := s.TopUp("k_nope", 1); err != ErrUnknown {
		t.Fatalf("TopUp unknown id = %v, want ErrUnknown", err)
	}

	// 上限随密钥一起落盘（重启后仍然生效）。
	if err := s.SetCreditLimit(k.ID, 9); err != nil {
		t.Fatalf("SetCreditLimit(9): %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.Keys) != 1 || f.Keys[0].CreditLimit != 9 {
		t.Fatalf("credit limit must be persisted, got %+v", f.Keys)
	}
}

// TestTopUpIgnoresUnlimitedKey 不限额的密钥不会被"充值"顺手加上限：
// 「加额度」与「变成有限额」是两个决定，不能由一个动作同时做出。
func TestTopUpIgnoresUnlimitedKey(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.Create("不限", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.TopUp(k.ID, 100); err != nil {
		t.Fatalf("TopUp: %v", err)
	}
	cur, _ := s.Get(k.ID)
	if cur.CreditLimit != 0 {
		t.Fatalf("unlimited key must stay unlimited after topup, got limit %v", cur.CreditLimit)
	}
}

// TestCreditLimitOldFileCompat 老 apikeys.json（没有 credit_limit 字段）读进来是
// 不限额：升级不该让在用的密钥突然全被拦下。
func TestCreditLimitOldFileCompat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "apikeys.json")
	plain := "sk-legacy-key"
	legacy := `{"version":1,"keys":[{"id":"k_old","name":"老的","prefix":"sk-legacy",
		"hash":"` + Hash(plain) + `","created_at":"2026-01-01T00:00:00Z",
		"requests":7,"total_tokens":123,"billed_credit":3.5}]}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	k, err := s.Lookup(plain)
	if err != nil {
		t.Fatalf("Lookup legacy key: %v", err)
	}
	if k.CreditLimit != 0 || !k.Unlimited() || k.Exhausted() {
		t.Fatalf("legacy key must be unlimited, got limit=%v exhausted=%v", k.CreditLimit, k.Exhausted())
	}
	// 老数据里已有的消费额不会因为"没上限"而变成超支。
	if k.BilledCredit != 3.5 {
		t.Fatalf("BilledCredit = %v, want 3.5", k.BilledCredit)
	}
	// 补设上限后立即按新口径判定。
	if err := s.SetCreditLimit(k.ID, 3.5); err != nil {
		t.Fatalf("SetCreditLimit: %v", err)
	}
	k, _ = s.Get(k.ID)
	if !k.Exhausted() {
		t.Fatalf("limit == already spent must be exhausted: %+v", k)
	}
}

// TestCreditLimitFloatingTolerance 浮点容差：按 token 乘出来的金额几乎不可能
// 精确等于上限，1e-9 以内必须算「用尽」，否则密钥会卡在「还能再用一次」上。
func TestCreditLimitFloatingTolerance(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWith(Spec{Name: "浮点", CreditLimit: 0.3})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	// 0.1 + 0.2 在 IEEE754 下是 0.30000000000000004，直接比较会判定"已超"，
	// 而 0.7 * 3 这类乘积又可能略小于上限。两种都要按容差处理。
	s.Record(k.ID, Delta{Realm: "cn", Model: "m", PromptTokens: 100000, TotalTokens: 100000})
	// 没配规则 → 金额 0；这里直接构造金额，验证的是比较逻辑本身。
	cur, _ := s.Get(k.ID)
	cur.BilledCredit = 0.1 + 0.2
	if !cur.Exhausted() {
		t.Fatalf("0.1+0.2 vs limit 0.3 must count as exhausted")
	}
	cur.BilledCredit = 0.3 - 5e-10
	if !cur.Exhausted() {
		t.Fatalf("within epsilon must count as exhausted")
	}
	cur.BilledCredit = 0.1
	if cur.Exhausted() {
		t.Fatalf("0.1 vs limit 0.3 must not be exhausted")
	}
}

// TestCreditLimitStatusUnaffected 配额不改 Status：状态仍是 active，
// 由面板/网关各自叠加"是否用尽"。这样过期/撤销的判定语义不变。
func TestCreditLimitStatusUnaffected(t *testing.T) {
	now := time.Now()
	k := Key{CreditLimit: 1, BilledCredit: 5}
	if got := k.Status(now); got != "active" {
		t.Fatalf("Status = %q, want active (quota must not leak into status)", got)
	}
	if !k.Exhausted() {
		t.Fatal("Exhausted should be true")
	}
}
