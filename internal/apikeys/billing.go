// 临时 SK 的计费规则与用量累计（本包第二阶段：从「只统计请求数/Token」升级为
// 「按模型单价算出金额」）。
//
// 设计取舍：
//   - 规则**可选**：PriceRules 为空 = 不计费，只保留原来的请求数/Token 统计。
//     不是所有管理员都想给临时 SK 定价（借给同事用、内部试用），强制填价格
//     只会让人随手写个假数字，反而污染统计。
//   - 规则**按模型**：同一条规则覆盖「域:模型」精确名、"模型" 跨域、"模型*" 前缀
//     通配（与白名单同一套匹配语义，见 modelPatternMatch）。Model 为空的条目是
//     兜底规则，只在没有任何具体规则命中时使用。
//   - 金额**在写入时算**（Record 里逐请求累加），不在读取时用「累计 Token × 当前
//     单价」反推：单价改了以后，历史账不能跟着变——那是最典型的「对不上账」。
//     代价是每次请求多一次极小的浮点乘法，可以忽略。
//   - 单位统一为「每 1M token」（与面板用量页的 credits/1M 口径一致），避免
//     "每 token 0.0000002" 这种没法核对的小数。
package apikeys

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// PriceRule 一条模型计费规则。金额单位由管理员自己定义（美元/人民币/积分都可），
// 网关只做「Token × 单价」的算术，不掺汇率与货币符号——写进备注里即可。
type PriceRule struct {
	// Model 规则作用的模型：""（兜底）/"cn:glm-5.2"（精确）/"glm-5.2"（跨域）/
	// "cn:claude*"（前缀通配）。语义与模型白名单完全一致，管理员不用学两套。
	Model string `json:"model"`
	// PromptPer1M 输入（未命中缓存）每 1M token 单价。
	PromptPer1M float64 `json:"prompt_per_1m"`
	// CompletionPer1M 输出每 1M token 单价。
	CompletionPer1M float64 `json:"completion_per_1m"`
	// CacheHitPer1M 命中前缀缓存的输入每 1M token 单价。
	// nil（未填）→ 缓存命中的输入按 PromptPer1M 计；显式填 0 → 缓存命中免费。
	// 用指针而不是 0 值，是为了区分「没配」和「配成 0」这两种完全不同的账。
	CacheHitPer1M *float64 `json:"cache_hit_per_1m,omitempty"`
	// PerRequest 每次成功请求的固定费用（可选；按次计费的套餐用）。
	PerRequest float64 `json:"per_request,omitempty"`
}

// Cost 算一次请求的金额。prompt 是输入总量，cacheHit 是其中命中前缀缓存的部分
// （上游没给缓存观测时传 0，即全部按 PromptPer1M 计）。
func (r PriceRule) Cost(prompt, completion, cacheHit int64) float64 {
	if prompt < 0 {
		prompt = 0
	}
	if completion < 0 {
		completion = 0
	}
	if cacheHit < 0 {
		cacheHit = 0
	}
	if cacheHit > prompt {
		cacheHit = prompt // 上游偶尔给出 hit > prompt 的脏数据，不能让账单变负资产
	}
	miss := prompt - cacheHit
	hitRate := r.PromptPer1M
	if r.CacheHitPer1M != nil {
		hitRate = *r.CacheHitPer1M
	}
	cost := r.PerRequest
	cost += float64(miss) / 1e6 * r.PromptPer1M
	cost += float64(cacheHit) / 1e6 * hitRate
	cost += float64(completion) / 1e6 * r.CompletionPer1M
	if math.IsNaN(cost) || math.IsInf(cost, 0) {
		return 0 // 单价填了 +Inf/NaN 之类的脏值：宁可算 0，也不要让累计值变 NaN 后污染整张表
	}
	return cost
}

// IsZero 报告这条规则是否「什么都不收」（用来在面板上提示「该规则不会产生费用」）。
func (r PriceRule) IsZero() bool {
	return r.PromptPer1M == 0 && r.CompletionPer1M == 0 && r.PerRequest == 0 &&
		(r.CacheHitPer1M == nil || *r.CacheHitPer1M == 0)
}

// modelPatternMatch 单条模式与 realm/bareModel 的匹配（白名单与计费规则共用）：
//  1. "realm:bare" 完全相等；
//  2. bare 完全相等（不限 realm）；
//  3. 末尾 "*" 的前缀匹配（"cn:claude*" / "deepseek*"）。
func modelPatternMatch(pattern, realm, bare string) bool {
	pat := strings.TrimSpace(pattern)
	if pat == "" {
		return false
	}
	full := realm + ":" + bare
	if pat == full || pat == bare {
		return true
	}
	if strings.HasSuffix(pat, "*") {
		head := strings.TrimSuffix(pat, "*")
		if strings.HasPrefix(full, head) || strings.HasPrefix(bare, head) {
			return true
		}
	}
	return false
}

// ruleFor 找该模型适用的规则：先扫具体规则（首个命中即用），最后才用兜底规则。
// 顺序不能反过来——兜底规则若排在前面，所有模型都会按兜底价计费，
// 具体规则形同虚设，而这种 bug 在面板上「金额有数」时极难被发现。
func (k Key) ruleFor(realm, bare string) (PriceRule, bool) {
	var fallback PriceRule
	hasFallback := false
	for _, r := range k.PriceRules {
		if strings.TrimSpace(r.Model) == "" {
			if !hasFallback {
				fallback, hasFallback = r, true
			}
			continue
		}
		if modelPatternMatch(r.Model, realm, bare) {
			return r, true
		}
	}
	if hasFallback {
		return fallback, true
	}
	return PriceRule{}, false
}

// ModelUsage 单个模型的累计用量（Key.Usage 里的一行）。
// 金额在 Record 时按当次生效的规则累加，之后改单价不影响历史行。
type ModelUsage struct {
	Model            string `json:"model"` // "cn:glm-5.2"
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	CacheHitTokens   int64  `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens  int64  `json:"cache_miss_tokens,omitempty"`
	// BilledCredit 按本密钥的计费规则算出的应计金额；无规则（或规则全 0）时恒为 0。
	BilledCredit float64 `json:"billed_credit"`
	// UpstreamCredit 上游 usage.credit 实际扣除的额度，与 BilledCredit 是两个口径：
	// 前者是平台真扣了多少，后者是管理员自己定的价。两者都留着才好对账。
	UpstreamCredit        float64 `json:"upstream_credit,omitempty"`
	UpstreamCreditSamples int64   `json:"upstream_credit_samples,omitempty"`
	// Billed 报告这个模型是否命中过计费规则（false = 只统计用量不计费）。
	Billed bool `json:"billed,omitempty"`
}

// Delta 一次成功请求的用量增量（由网关侧填好，本包只负责累计与计费）。
// 与 usage.Delta / pool.TokenUsageDelta 同形但独立定义，避免包间循环依赖。
type Delta struct {
	Realm             string
	Model             string // 裸模型名（不带 realm 前缀）
	PromptTokens      int64
	CompletionTokens  int64
	TotalTokens       int64
	CacheHitTokens    int64
	CacheMissTokens   int64
	HasCache          bool
	UpstreamCredit    float64
	HasUpstreamCredit bool
	IP                string
}

// Record 累计一次成功请求的用量，并按规则计费。
// 只改内存并置脏，落盘交给后台 flusher（请求路径上不做磁盘 IO）。
func (s *Store) Record(id string, d Delta) {
	if id == "" {
		return
	}
	realm := strings.TrimSpace(d.Realm)
	if realm == "" {
		realm = "cn"
	}
	model := strings.TrimSpace(d.Model)
	if model == "" {
		model = "(unknown)"
	}
	full := realm + ":" + model

	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.byID[id]
	if !ok {
		return
	}

	total := d.TotalTokens
	if total <= 0 {
		total = d.PromptTokens + d.CompletionTokens
	}

	k.Requests++
	if total > 0 {
		k.TotalTokens += total
	}
	if d.HasCache {
		k.CacheHitTokens += d.CacheHitTokens
		k.CacheMissTokens += d.CacheMissTokens
	}
	k.LastUsedAt = s.clock()
	if d.IP != "" {
		k.LastIP = d.IP
	}

	row := k.usageRowLocked(full)
	row.Requests++
	row.PromptTokens += d.PromptTokens
	row.CompletionTokens += d.CompletionTokens
	row.TotalTokens += total
	if d.HasCache {
		row.CacheHitTokens += d.CacheHitTokens
		row.CacheMissTokens += d.CacheMissTokens
	}
	if rule, ok := k.ruleFor(realm, model); ok {
		// 缓存命中数只在「上游给了观测」时才是真值；否则按 0 处理（全额按输入价），
		// 宁可多算一点，也不要凭空给出不存在的折扣。
		hit := int64(0)
		if d.HasCache {
			hit = d.CacheHitTokens
		}
		cost := rule.Cost(d.PromptTokens, d.CompletionTokens, hit)
		row.BilledCredit += cost
		k.BilledCredit += cost
		row.Billed = true
	}
	if d.HasUpstreamCredit {
		row.UpstreamCredit += d.UpstreamCredit
		row.UpstreamCreditSamples++
		k.UpstreamCredit += d.UpstreamCredit
		k.UpstreamCreditSamples++
	}
	s.dirty.Store(true)
}

// usageRowLocked 取（必要时创建）一条模型用量行。调用方须持有写锁。
func (k *Key) usageRowLocked(full string) *ModelUsage {
	for i := range k.Usage {
		if k.Usage[i].Model == full {
			return &k.Usage[i]
		}
	}
	k.Usage = append(k.Usage, ModelUsage{Model: full})
	return &k.Usage[len(k.Usage)-1]
}

// UsageRows 返回按模型拆分的用量副本（面板「用量明细」用）；不存在返回 false。
func (s *Store) UsageRows(id string) ([]ModelUsage, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.byID[id]
	if !ok {
		return nil, false
	}
	out := make([]ModelUsage, len(k.Usage))
	copy(out, k.Usage)
	return out, true
}

// SetPriceRules 覆盖计费规则（nil/空 = 不计费，只统计用量）。返回落盘错误。
func (s *Store) SetPriceRules(id string, rules []PriceRule) error {
	normalized := NormalizePriceRules(rules)
	return s.mutate(id, func(k *Key, now time.Time) bool {
		k.PriceRules = normalized
		return true
	})
}

// NormalizePriceRules 清洗规则：去空白、负价归零、按模型模式去重（保序）。
// 负价一律归零而不是报错：面板上输错一个减号不该让整次保存失败，
// 而「负价」在账务上没有任何合法含义。
func NormalizePriceRules(rules []PriceRule) []PriceRule {
	if len(rules) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(rules))
	out := make([]PriceRule, 0, len(rules))
	for _, r := range rules {
		r.Model = strings.TrimSpace(r.Model)
		if r.PromptPer1M < 0 || math.IsNaN(r.PromptPer1M) {
			r.PromptPer1M = 0
		}
		if r.CompletionPer1M < 0 || math.IsNaN(r.CompletionPer1M) {
			r.CompletionPer1M = 0
		}
		if r.PerRequest < 0 || math.IsNaN(r.PerRequest) {
			r.PerRequest = 0
		}
		if r.CacheHitPer1M != nil {
			v := *r.CacheHitPer1M
			if v < 0 || math.IsNaN(v) {
				v = 0
			}
			r.CacheHitPer1M = &v
		}
		if seen[r.Model] {
			continue
		}
		seen[r.Model] = true
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DescribePriceRules 单行描述（日志用）。
func DescribePriceRules(rules []PriceRule) string {
	if len(rules) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(rules))
	for _, r := range rules {
		m := r.Model
		if m == "" {
			m = "*"
		}
		hit := "-"
		if r.CacheHitPer1M != nil {
			hit = fmt.Sprintf("%g", *r.CacheHitPer1M)
		}
		parts = append(parts, fmt.Sprintf("%s(in=%g out=%g hit=%s req=%g)", m, r.PromptPer1M, r.CompletionPer1M, hit, r.PerRequest))
	}
	return strings.Join(parts, " ")
}
