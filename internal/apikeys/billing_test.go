package apikeys

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
)

// 本文件覆盖「临时 SK 按模型计费」的核心口径（billing.go）。
//
// 为什么单独一个文件：计费是唯一「算错了也不会报错」的模块——金额只是个数字，
// 少算一位、多算一位、兜底规则抢了具体规则的位，全都能安静地跑下去。
// 所以这里把每条口径都钉成断言，而不是靠人工 review 看公式。

func pf(v float64) *float64 { return &v }

// 规则换算：miss 按输入价、hit 按缓存价（未配则跟随输入价）、输出按输出价、外加每请求固定费。
func TestPriceRuleCost(t *testing.T) {
	cases := []struct {
		name                    string
		rule                    PriceRule
		prompt, completion, hit int64
		want                    float64
	}{
		{
			// 每 1M 输入 3 + 每 1M 输出 15 → 2M 输入 + 1M 输出 = 6 + 15
			name: "linear", rule: PriceRule{PromptPer1M: 3, CompletionPer1M: 15},
			prompt: 2_000_000, completion: 1_000_000, want: 21,
		},
		{
			// 缓存有单独单价时，命中部分必须按 hit 价算，而不是按输入价
			name: "cache hit cheaper", rule: PriceRule{PromptPer1M: 3, CompletionPer1M: 15, CacheHitPer1M: pf(0.3)},
			prompt: 1_000_000, hit: 1_000_000, want: 0.3,
		},
		{
			// 未配 cache 价（nil）= 命中按输入价，等价于「没有缓存折扣」
			name: "cache nil falls back to prompt rate", rule: PriceRule{PromptPer1M: 3},
			prompt: 1_000_000, hit: 1_000_000, want: 3,
		},
		{
			// 显式 0 与 nil 语义不同：0 = 缓存完全免费
			name: "cache explicit zero is free", rule: PriceRule{PromptPer1M: 3, CacheHitPer1M: pf(0)},
			prompt: 1_000_000, hit: 1_000_000, want: 0,
		},
		{
			// 部分命中：500k miss × 3 + 500k hit × 0.3 = 1.5 + 0.15
			name: "partial cache", rule: PriceRule{PromptPer1M: 3, CacheHitPer1M: pf(0.3)},
			prompt: 1_000_000, hit: 500_000, want: 1.65,
		},
		{
			// 上游偶发给出 hit > prompt 的脏数据：钳到 prompt，账单不能变负数
			name: "hit clamped to prompt", rule: PriceRule{PromptPer1M: 3},
			prompt: 10, hit: 1000, want: 10.0 / 1e6 * 3,
		},
		{
			// 每请求固定费哪怕 token 为 0 也要收（按次计费的套餐）
			name: "per request only", rule: PriceRule{PerRequest: 0.02},
			want: 0.02,
		},
		{
			// 全空规则 = 不收费
			name: "zero rule", rule: PriceRule{},
			prompt: 1_000_000, completion: 1_000_000, want: 0,
		},
	}
	for _, c := range cases {
		got := c.rule.Cost(c.prompt, c.completion, c.hit)
		if math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: cost = %v, want %v", c.name, got, c.want)
		}
	}
}

// 脏输入不许污染累计值：负 token 归 0、NaN/Inf 单价算 0。
func TestPriceRuleCostDirtyInputs(t *testing.T) {
	r := PriceRule{PromptPer1M: 3, CompletionPer1M: 15}
	if got := r.Cost(-100, -100, -100); got != 0 {
		t.Fatalf("negative tokens: cost = %v, want 0", got)
	}
	if got := (PriceRule{PromptPer1M: math.NaN()}).Cost(1_000_000, 0, 0); got != 0 {
		t.Fatalf("NaN price: cost = %v, want 0", got)
	}
	if got := (PriceRule{CompletionPer1M: math.Inf(1)}).Cost(0, 1_000_000, 0); got != 0 {
		t.Fatalf("Inf price: cost = %v, want 0", got)
	}
}

// 规则匹配：具体规则优先，兜底（Model == ""）必须最后才用。
// 顺序若反过来，所有模型都会按兜底价计费，而面板上「金额有数」看不出错。
func TestRuleForPrecedence(t *testing.T) {
	k := Key{PriceRules: []PriceRule{
		{Model: "", PromptPer1M: 1},           // 兜底价：故意排在前面
		{Model: "cn:glm-5.2", PromptPer1M: 9}, // 精确
		{Model: "deepseek*", PromptPer1M: 7},  // 前缀（跨域）
		{Model: "kimi-k2", PromptPer1M: 5},    // 裸名（任意域）
	}}
	cases := []struct {
		realm, bare string
		wantPrice   float64
	}{
		{"cn", "glm-5.2", 9},     // 精确胜兜底
		{"cn", "deepseek-v4", 7}, // 前缀胜兜底
		{"us", "deepseek-v4", 7}, // 前缀跨域
		{"cn", "kimi-k2", 5},
		{"us", "kimi-k2", 5}, // 裸名跨域
		{"cn", "other", 1},   // 只有兜底能命中
	}
	for _, c := range cases {
		r, ok := k.ruleFor(c.realm, c.bare)
		if !ok {
			t.Fatalf("%s:%s should match a rule", c.realm, c.bare)
		}
		if r.PromptPer1M != c.wantPrice {
			t.Errorf("%s:%s matched price %v, want %v", c.realm, c.bare, r.PromptPer1M, c.wantPrice)
		}
	}

	// 没有兜底、也没有具体规则命中 → 不计费（而不是「算 0 元也算计费」）。
	k2 := Key{PriceRules: []PriceRule{{Model: "cn:glm-5.2", PromptPer1M: 9}}}
	if _, ok := k2.ruleFor("cn", "other"); ok {
		t.Fatal("unmatched model without fallback should not be billed")
	}
	// 一条规则都没有 → 不计费。
	if _, ok := (Key{}).ruleFor("cn", "glm-5.2"); ok {
		t.Fatal("empty rules should not bill")
	}
}

// 归一化：负价归零、去重（保序）、空表 → nil。
func TestNormalizePriceRules(t *testing.T) {
	out := NormalizePriceRules([]PriceRule{
		{Model: "  cn:a  ", PromptPer1M: -5, CompletionPer1M: 10, CacheHitPer1M: pf(-1)},
		{Model: "cn:a", PromptPer1M: 99}, // 重复：后一条必须被丢掉
		{Model: "", PerRequest: -1},
	})
	if len(out) != 2 {
		t.Fatalf("want 2 rules after dedupe, got %d: %+v", len(out), out)
	}
	if out[0].Model != "cn:a" || out[0].PromptPer1M != 0 || out[0].CompletionPer1M != 10 {
		t.Fatalf("negative price must clamp to 0, got %+v", out[0])
	}
	if out[0].CacheHitPer1M == nil || *out[0].CacheHitPer1M != 0 {
		t.Fatalf("negative cache price must clamp to 0, got %v", out[0].CacheHitPer1M)
	}
	if out[1].PerRequest != 0 {
		t.Fatalf("negative per-request must clamp to 0, got %+v", out[1])
	}
	if got := NormalizePriceRules(nil); got != nil {
		t.Fatalf("nil rules must stay nil, got %+v", got)
	}
	if got := NormalizePriceRules([]PriceRule{}); got != nil {
		t.Fatalf("empty rules must become nil, got %+v", got)
	}
}

// Record 累加：请求数 / token / 缓存 / 金额都按模型分行；没配规则时金额恒 0。
func TestRecordAccumulatesAndBill(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWithRules("计费", 0, nil, "", []PriceRule{
		{Model: "cn:glm-5.2", PromptPer1M: 3, CompletionPer1M: 15},
	})
	if err != nil {
		t.Fatalf("CreateWithRules: %v", err)
	}

	s.Record(k.ID, Delta{
		Realm: "cn", Model: "glm-5.2",
		PromptTokens: 1_000_000, CompletionTokens: 1_000_000, TotalTokens: 2_000_000,
		CacheHitTokens: 400_000, CacheMissTokens: 600_000, HasCache: true,
		UpstreamCredit: 0.5, HasUpstreamCredit: true,
		IP: "1.2.3.4",
	})
	// 第二次：不带缓存观测（HasCache=false），金额仍按全额输入价算
	s.Record(k.ID, Delta{
		Realm: "cn", Model: "glm-5.2",
		PromptTokens: 1_000_000, TotalTokens: 1_000_000,
	})

	got, ok := s.Get(k.ID)
	if !ok {
		t.Fatal("key disappeared")
	}
	if got.Requests != 2 {
		t.Fatalf("requests = %d, want 2", got.Requests)
	}
	if got.TotalTokens != 3_000_000 {
		t.Fatalf("total tokens = %d, want 3e6", got.TotalTokens)
	}
	// 未配缓存价 → 命中按输入价：(1M + 1M) × 3 / 1M + 1M × 15 / 1M = 6 + 15 = 21
	if math.Abs(got.BilledCredit-21) > 1e-9 {
		t.Fatalf("billed credit = %v, want 21", got.BilledCredit)
	}
	if math.Abs(got.UpstreamCredit-0.5) > 1e-9 || got.UpstreamCreditSamples != 1 {
		t.Fatalf("upstream credit = %v/%d, want 0.5/1", got.UpstreamCredit, got.UpstreamCreditSamples)
	}
	if len(got.Usage) != 1 || got.Usage[0].Model != "cn:glm-5.2" {
		t.Fatalf("usage rows = %+v, want one row cn:glm-5.2", got.Usage)
	}
	if !got.Usage[0].Billed {
		t.Fatal("usage row should be marked billed")
	}
	if got.LastIP != "1.2.3.4" {
		t.Fatalf("last ip = %q", got.LastIP)
	}

	// 无规则密钥：只统计，不计费。
	k2, _, err := s.Create("只统计", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.Record(k2.ID, Delta{Realm: "cn", Model: "glm-5.2", PromptTokens: 1000, CompletionTokens: 1000, TotalTokens: 2000})
	got2, _ := s.Get(k2.ID)
	if got2.Requests != 1 || got2.TotalTokens != 2000 {
		t.Fatalf("usage-only key should still count: %+v", got2)
	}
	if got2.BilledCredit != 0 {
		t.Fatalf("usage-only key must not be billed, got %v", got2.BilledCredit)
	}
	if len(got2.Usage) != 1 || got2.Usage[0].Billed {
		t.Fatalf("usage-only row must exist but not billed: %+v", got2.Usage)
	}
}

// 未知 ID / 空 ID 的 Record 必须安静丢弃（网关侧可能在密钥被删后仍走完 defer）。
func TestRecordUnknownKeyIsNoop(t *testing.T) {
	s, _ := newTestStore(t)
	s.Record("", Delta{Realm: "cn", Model: "x", TotalTokens: 10})
	s.Record("k_missing", Delta{Realm: "cn", Model: "x", TotalTokens: 10})
	if n := len(s.List()); n != 0 {
		t.Fatalf("noop Record must not create keys, got %d", n)
	}
}

// Touch 是旧接口（无模型维度），必须与 Record 走同一条累计路径。
func TestTouchDelegatesToRecord(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.Create("t", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.Touch(k.ID, 1234, "9.9.9.9")
	got, _ := s.Get(k.ID)
	if got.Requests != 1 || got.TotalTokens != 1234 || got.LastIP != "9.9.9.9" {
		t.Fatalf("Touch should accumulate like Record: %+v", got)
	}
	if len(got.Usage) != 1 || got.Usage[0].Model != "cn:(unknown)" {
		t.Fatalf("Touch row = %+v, want cn:(unknown)", got.Usage)
	}
}

// 落盘 → 重载：规则与账目必须原样回来（含显式 0 与 nil 的区别）。
func TestPriceRulesAndUsagePersist(t *testing.T) {
	s, path := newTestStore(t)
	k, _, err := s.CreateWithRules("p", 0, nil, "", []PriceRule{
		{Model: "cn:a", PromptPer1M: 1, CacheHitPer1M: pf(0)},
		{Model: "", PerRequest: 0.1},
	})
	if err != nil {
		t.Fatalf("CreateWithRules: %v", err)
	}
	s.Record(k.ID, Delta{Realm: "cn", Model: "a", PromptTokens: 1_000_000, TotalTokens: 1_000_000})
	s.Record(k.ID, Delta{Realm: "us", Model: "b", CompletionTokens: 500_000, TotalTokens: 500_000, HasUpstreamCredit: true, UpstreamCredit: 2})
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// 文件里不该出现明文，但必须有 price_rules / usage。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.Keys) != 1 || len(f.Keys[0].PriceRules) != 2 || len(f.Keys[0].Usage) != 2 {
		t.Fatalf("persisted payload = %+v", f.Keys)
	}

	s2, err := New(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, ok := s2.Get(k.ID)
	if !ok {
		t.Fatal("key lost after reload")
	}
	if len(got.PriceRules) != 2 || got.PriceRules[0].CacheHitPer1M == nil || *got.PriceRules[0].CacheHitPer1M != 0 {
		t.Fatalf("rules not round-tripped: %+v", got.PriceRules)
	}
	if got.Requests != 2 || math.Abs(got.BilledCredit-1.1) > 1e-9 {
		// cn:a 1M 输入 × 1（缓存 0 但没报缓存观测 → 全额输入价）+ 兜底每请求 0.1 × 2 = 1.2
		// 说明：兜底只对「没命中具体规则」的 us:b 生效 → 1 (具体) + 0.1 (兜底) = 1.1
		t.Fatalf("billed credit after reload = %v (requests %d), want 1.1", got.BilledCredit, got.Requests)
	}
	if len(got.Usage) != 2 || got.Usage[1].UpstreamCredit != 2 {
		t.Fatalf("usage rows after reload = %+v", got.Usage)
	}

	// 改规则不影响历史金额（金额是写入时算好的）。
	if err := s2.SetPriceRules(k.ID, []PriceRule{{Model: "", PromptPer1M: 1000}}); err != nil {
		t.Fatalf("SetPriceRules: %v", err)
	}
	after, _ := s2.Get(k.ID)
	if math.Abs(after.BilledCredit-got.BilledCredit) > 1e-9 {
		t.Fatalf("changing prices must not rewrite history: %v -> %v", got.BilledCredit, after.BilledCredit)
	}
}

// UsageRows 返回副本（面板只读明细，不能把内部切片漏出去被改）。
func TestUsageRowsIsCopy(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWithRules("u", 0, nil, "", []PriceRule{{Model: "", PromptPer1M: 1}})
	if err != nil {
		t.Fatalf("CreateWithRules: %v", err)
	}
	s.Record(k.ID, Delta{Realm: "cn", Model: "a", PromptTokens: 1000, TotalTokens: 1000})

	rows, ok := s.UsageRows(k.ID)
	if !ok || len(rows) != 1 {
		t.Fatalf("UsageRows = %+v, %v", rows, ok)
	}
	rows[0].Requests = 999
	again, _ := s.UsageRows(k.ID)
	if again[0].Requests != 1 {
		t.Fatal("UsageRows must return a copy")
	}
	if _, ok := s.UsageRows("k_missing"); ok {
		t.Fatal("missing id should report false")
	}
}

// SetPriceRules(nil) 清空规则 = 以后不再计费，但已发生的金额保留。
func TestSetPriceRulesClearsBilling(t *testing.T) {
	s, _ := newTestStore(t)
	k, _, err := s.CreateWithRules("c", 0, nil, "", []PriceRule{{Model: "", PerRequest: 1}})
	if err != nil {
		t.Fatalf("CreateWithRules: %v", err)
	}
	s.Record(k.ID, Delta{Realm: "cn", Model: "a", TotalTokens: 10})
	if err := s.SetPriceRules(k.ID, nil); err != nil {
		t.Fatalf("SetPriceRules: %v", err)
	}
	s.Record(k.ID, Delta{Realm: "cn", Model: "a", TotalTokens: 10})
	got, _ := s.Get(k.ID)
	if got.PriceRules != nil {
		t.Fatalf("rules should be cleared, got %+v", got.PriceRules)
	}
	if math.Abs(got.BilledCredit-1) > 1e-9 {
		t.Fatalf("only the first request should be billed, got %v", got.BilledCredit)
	}
	if got.Usage[0].Requests != 2 {
		t.Fatalf("both requests must still be counted, got %d", got.Usage[0].Requests)
	}
}

// DescribePriceRules 是日志用的单行描述，空表要能明显看出「不计费」。
func TestDescribePriceRules(t *testing.T) {
	if got := DescribePriceRules(nil); got != "none" {
		t.Fatalf("empty = %q, want none", got)
	}
	got := DescribePriceRules([]PriceRule{{Model: "", PromptPer1M: 1, CacheHitPer1M: pf(0.5)}})
	if !strings.Contains(got, "*(") || !strings.Contains(got, "hit=0.5") {
		t.Fatalf("describe = %q", got)
	}
}
