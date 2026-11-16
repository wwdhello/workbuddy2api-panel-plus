// 面板「密钥」页后端：签发 / 撤销 / 恢复 / 立即到期 / 删除临时 SK。
//
// 与网关侧的分工（internal/server/apiauth.go）：本文件只管「管理动作」，
// 校验与准入在网关侧完成；两者共享同一个 *apikeys.Store 实例（main 注入），
// 因此面板上一撤销，下一个请求立刻 401（Lookup 每次实时判定，不做缓存）。
package panel

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apikeys"
)

// apiKeyView 是面板列表里的单行：元数据 + 当前状态（状态是「此刻」的判定结果，
// 不落盘——落盘的状态会随时间失效，读出来必然骗人）。
type apiKeyView struct {
	apikeys.Key
	Status string `json:"status"` // active / expired / revoked
}

// MarshalJSON 白名单输出字段：把 Hash（SHA-256 摘要）挡在面板响应之外。
//
// 摘要不可逆、泄露也无法还原明文，但它对界面毫无用处，而面板 JSON 会被浏览器
// 缓存 / 开发者工具 / 剪贴板带走——密钥凭据的任何片段都不必要出现在这些地方。
// 其余字段按「零值省略」输出，前端对缺失字段的兜底（永不过期 / 不限模型 /
// 未使用）与原来一致。
func (v apiKeyView) MarshalJSON() ([]byte, error) {
	m := map[string]any{
		"id":                v.ID,
		"name":              v.Name,
		"prefix":            v.Prefix,
		"note":              v.Note,
		"created_at":        v.CreatedAt,
		"models":            v.Models,
		"price_rules":       v.PriceRules,
		"requests":          v.Requests,
		"total_tokens":      v.TotalTokens,
		"prompt_tokens":     v.PromptTokens,
		"completion_tokens": v.CompletionTokens,
		"billed_credit":     v.BilledCredit,
		"credit_limit":      v.CreditLimit,
		// spent 与 billed_credit 是同一个数（按自定价累计的已消费额），另起一个
		// 名字只为让前端「余额」列读起来自洽：余额 = credit_limit - spent。
		"spent":     v.BilledCredit,
		"remaining": remainingOrNil(v.Key),
		"status":    v.Status,
	}
	if !v.ExpiresAt.IsZero() {
		m["expires_at"] = v.ExpiresAt
	}
	if !v.RevokedAt.IsZero() {
		m["revoked_at"] = v.RevokedAt
	}
	if !v.LastUsedAt.IsZero() {
		m["last_used_at"] = v.LastUsedAt
	}
	if v.LastIP != "" {
		m["last_ip"] = v.LastIP
	}
	if v.CacheHitTokens > 0 || v.CacheMissTokens > 0 {
		m["cache_hit_tokens"] = v.CacheHitTokens
		m["cache_miss_tokens"] = v.CacheMissTokens
	}
	// 上游额度只在「观测到过」时透出：全 0 既可能是没观测，也可能是真的 0，
	// 前端拿到 0 会显示「上游扣了 0」，那是错的。
	if v.UpstreamCreditSamples > 0 {
		m["upstream_credit"] = v.UpstreamCredit
	}
	return json.Marshal(m)
}

// newAPIKeyView 组装列表行：把「此刻」的状态算出来，并在密钥本身可用的情况下
// 额外区分出「余额用尽」。
//
// 为什么把 exhausted 做进 status 而不是让前端自己算：状态筛选下拉、状态徽标、
// 「是否还能调用」三处判断必须同源；前端各自拿 remaining 比 0，迟早出现
// 「筛『已用尽』能筛出来、徽标却写着生效中」这种自相矛盾的界面。
// 已过期/已撤销的密钥保持原状态——那才是使用者第一个会撞到的原因。
func newAPIKeyView(k apikeys.Key, now time.Time) apiKeyView {
	st := k.Status(now)
	if st == "active" && k.Exhausted() {
		st = "exhausted"
	}
	return apiKeyView{Key: k, Status: st}
}

// remainingOrNil 剩余额度：不限额返回 nil（JSON 里是 "remaining":null），
// 前端据此显示「不限额」。
//
// 为什么不直接给一个巨大数字或 -1：两者都会被前端当成真实额度画进进度条，
// 而「有没有额度」与「额度是多少」是两个判断。显式给 null 而不是省掉这个键，
// 也让前端只需 `remaining == null` 一处判断，不必区分「字段没来」与「不限额」。
func remainingOrNil(k apikeys.Key) *float64 {
	if k.Unlimited() {
		return nil
	}
	v := k.Remaining()
	return &v
}

// apiKeys 列表（含一次性明文之外的元数据）。store 未注入 → 501，
// 让前端明确「本实例没开这个功能」，而不是显示一个永远空着的表。
func (p *Panel) apiKeys(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	now := time.Now()
	keys := p.cfg.TempKeys.List()
	out := make([]apiKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, newAPIKeyView(k, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

// apiKeyCreate 签发一把新密钥。请求体：
//
//	{"name":"张三","ttl_hours":24,"models":["cn:deepseek*"],"note":"外包","credit_limit":10}
//
// credit_limit（可选）是该密钥的**余额上限**：累计金额达到它后拒绝调用；
// 缺省/0 = 不限额。金额单位与 price_rules 同口径（管理员自定）。
// 注意：没有 price_rules 时金额恒为 0，余额永远不会消耗（面板会提示）。
//
// ttl_hours > 0 = 相对到期；ttl_hours 缺省/0 = 永不过期；
// expires_at（RFC3339）优先于 ttl_hours（前端「自定义时间」用）。
// 响应里带 plaintext——**只此一次**，store 只存摘要，谁也读不回来。
func (p *Panel) apiKeyCreate(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	var req struct {
		Name        string              `json:"name"`
		TTLHours    float64             `json:"ttl_hours"`
		ExpiresAt   string              `json:"expires_at"`
		Models      []string            `json:"models"`
		Note        string              `json:"note"`
		PriceRules  []apikeys.PriceRule `json:"price_rules"`
		CreditLimit float64             `json:"credit_limit"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	expiresAt, err := parseExpiry(req.TTLHours, req.ExpiresAt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var ttl time.Duration
	if !expiresAt.IsZero() {
		ttl = time.Until(expiresAt)
		if ttl <= 0 {
			writeErr(w, http.StatusBadRequest, "expires_at must be in the future")
			return
		}
	}
	key, plain, err := p.cfg.TempKeys.CreateWith(apikeys.Spec{
		Name:        req.Name,
		TTL:         ttl,
		Models:      req.Models,
		Note:        req.Note,
		PriceRules:  req.PriceRules,
		CreditLimit: req.CreditLimit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "create api key: "+err.Error())
		return
	}
	// 白名单以「规范化后的结果」为准回填：前端拿到什么就展示什么，
	// 不会出现「输入了 3 条、实际存了 2 条（去重）」的错位。
	log.Printf("panel: 签发临时 SK id=%s name=%q models=%v expires=%s rules=%s limit=%s",
		key.ID, key.Name, key.Models, fmtExpiry(key.ExpiresAt), apikeys.DescribePriceRules(key.PriceRules),
		fmtLimit(key.CreditLimit))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"key":    plain,
		"record": newAPIKeyView(key, time.Now()),
	})
}

// apiKeyRevoke 撤销（保留记录可审计）。
func (p *Panel) apiKeyRevoke(w http.ResponseWriter, r *http.Request) {
	p.mutateKey(w, r, "revoke", func(id string) error { return p.cfg.TempKeys.Revoke(id) })
}

// apiKeyRestore 解除撤销（事后反悔；已过期的仍然过期）。
func (p *Panel) apiKeyRestore(w http.ResponseWriter, r *http.Request) {
	p.mutateKey(w, r, "restore", func(id string) error { return p.cfg.TempKeys.Restore(id) })
}

// apiKeyExpire 立即到期（需求里的「手动到期」）。
func (p *Panel) apiKeyExpire(w http.ResponseWriter, r *http.Request) {
	p.mutateKey(w, r, "expire", func(id string) error { return p.cfg.TempKeys.ExpireNow(id) })
}

// apiKeyDelete 彻底删除（与撤销的区别：删掉后列表里再也查不到，适合「签错了」）。
func (p *Panel) apiKeyDelete(w http.ResponseWriter, r *http.Request) {
	p.mutateKey(w, r, "delete", func(id string) error { return p.cfg.TempKeys.Delete(id) })
}

// apiKeyUpdate 改期 / 改模型白名单 / 改名字与备注（不动明文，也不需要）。
// 请求体与 Create 同构，只处理出现过的字段：
//   - 带 "expires_at"（可空串 = 永不过期）→ 改到期；
//   - 带 "models"（[] 或 null → 取消限制）→ 改白名单；
//   - 带 "credit_limit"（0 → 取消限额）→ 改余额上限；
//   - 带 "name"/"note" 非空 → 改展示信息。
func (p *Panel) apiKeyUpdate(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	id := r.PathValue("id")
	if _, ok := p.cfg.TempKeys.Get(id); !ok {
		writeErr(w, http.StatusNotFound, "api key not found")
		return
	}
	var req struct {
		Name       string               `json:"name"`
		Note       string               `json:"note"`
		Models     *[]string            `json:"models"`
		ExpiresAt  *string              `json:"expires_at"`
		TTLHours   float64              `json:"ttl_hours"`
		PriceRules *[]apikeys.PriceRule `json:"price_rules"`
		// CreditLimit 指针：与 price_rules 同样的「缺省 = 不改」语义。
		// 用值类型会让「只改到期时间」的请求把上限静默清成 0（= 取消限额），
		// 而这种事故只在「下个月发现超支」时才暴露。
		CreditLimit *float64 `json:"credit_limit"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.ExpiresAt != nil || req.TTLHours > 0 {
		var raw string
		if req.ExpiresAt != nil {
			raw = *req.ExpiresAt
		}
		at, err := parseExpiry(req.TTLHours, raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := p.cfg.TempKeys.SetExpiry(id, at); err != nil {
			writeKeyErr(w, err)
			return
		}
	}
	if req.Models != nil {
		if err := p.cfg.TempKeys.SetModels(id, *req.Models); err != nil {
			writeKeyErr(w, err)
			return
		}
	}
	// price_rules 用指针接收：null/缺省 = 不改规则；[] = 清空（改为不计费）。
	// 用值类型会把「前端没传这个字段」当成清空，一编辑到期时间就把价目表抹掉。
	if req.PriceRules != nil {
		if err := p.cfg.TempKeys.SetPriceRules(id, *req.PriceRules); err != nil {
			writeKeyErr(w, err)
			return
		}
		log.Printf("panel: 临时 SK 改计费规则 id=%s rules=%s", id,
			apikeys.DescribePriceRules(apikeys.NormalizePriceRules(*req.PriceRules)))
	}
	if req.CreditLimit != nil {
		if err := p.cfg.TempKeys.SetCreditLimit(id, *req.CreditLimit); err != nil {
			writeKeyErr(w, err)
			return
		}
		log.Printf("panel: 临时 SK 改余额上限 id=%s limit=%s", id, fmtLimit(*req.CreditLimit))
	}
	if strings.TrimSpace(req.Name) != "" || strings.TrimSpace(req.Note) != "" {
		if err := p.cfg.TempKeys.SetMeta(id, req.Name, req.Note); err != nil {
			writeKeyErr(w, err)
			return
		}
	}
	key, _ := p.cfg.TempKeys.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"record": newAPIKeyView(key, time.Now()),
	})
}

// apiKeyTopUp 给密钥加额度（POST {"amount":10}）。
//
// 与「改余额上限」分开成一个动作，是因为它们在面板上是两种意图：
// 编辑弹窗里填的是「总共多少」，而「充值」是「在现有基础上再加多少」。
// 后者若也走覆盖式写入，管理员得先心算「已用 + 要加的」再填进去，算错就是超发。
func (p *Panel) apiKeyTopUp(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	id := r.PathValue("id")
	var req struct {
		Amount float64 `json:"amount"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !(req.Amount > 0) {
		writeErr(w, http.StatusBadRequest, "amount must be greater than 0")
		return
	}
	if err := p.cfg.TempKeys.TopUp(id, req.Amount); err != nil {
		writeKeyErr(w, err)
		return
	}
	key, _ := p.cfg.TempKeys.Get(id)
	log.Printf("panel: 临时 SK 充值 id=%s amount=%s limit=%s", id, fmtLimit(req.Amount), fmtLimit(key.CreditLimit))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"record": newAPIKeyView(key, time.Now()),
	})
}

// apiKeyUsage 单把密钥的按模型用量明细（面板「明细」抽屉）。
//
// 明细直接来自 Key.Usage（写入时按模型累加），不是从全局 usage.Recorder 反查：
//   - 全局记录器的桶是按「小时 × 账号 × 模型」，没有密钥维度，反查不出「这把
//     密钥用了多少」；
//   - 临时 SK 的账要能独立于全局用量存活（全局桶 90 天折叠成日桶、更早的直接
//     丢弃，而密钥账目是给使用者对账用的，不能跟着一起过期）。
func (p *Panel) apiKeyUsage(w http.ResponseWriter, r *http.Request) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	id := r.PathValue("id")
	rows, ok := p.cfg.TempKeys.UsageRows(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "api key not found")
		return
	}
	// 金额大的排前面：管理员打开明细首先想看「哪个模型在花钱」。
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].BilledCredit != rows[j].BilledCredit {
			return rows[i].BilledCredit > rows[j].BilledCredit
		}
		if rows[i].TotalTokens != rows[j].TotalTokens {
			return rows[i].TotalTokens > rows[j].TotalTokens
		}
		return rows[i].Model < rows[j].Model
	})
	writeJSON(w, http.StatusOK, map[string]any{"models": rows})
}

// apiKeyModels 给「限定模型」多选用的模型清单：直接复用面板 /panel/api/models
// 的实现（同一份探测缓存），前端只需把 id 填进白名单。
func (p *Panel) apiKeyModels(w http.ResponseWriter, r *http.Request) { p.models(w, r) }

// mutateKey 是四个「只改状态」接口的共同外壳：统一 501/404/500 与响应形态。
func (p *Panel) mutateKey(w http.ResponseWriter, r *http.Request, action string, fn func(string) error) {
	if p.cfg.TempKeys == nil {
		writeErr(w, http.StatusNotImplemented, "api key management is not enabled")
		return
	}
	id := r.PathValue("id")
	if err := fn(id); err != nil {
		writeKeyErr(w, err)
		return
	}
	log.Printf("panel: 临时 SK %s id=%s", action, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeKeyErr 把 apikeys 的错误映射成 HTTP 状态：不存在 → 404，其余 → 500。
func writeKeyErr(w http.ResponseWriter, err error) {
	if errors.Is(err, apikeys.ErrUnknown) {
		writeErr(w, http.StatusNotFound, "api key not found")
		return
	}
	writeErr(w, http.StatusInternalServerError, err.Error())
}

// parseExpiry 解析到期时间：expires_at（RFC3339 或 "2006-01-02T15:04" 本地时间形态）
// 优先；否则用 ttl_hours 相对当前时间。两者都空 → 零值（永不过期）。
func parseExpiry(ttlHours float64, expiresAt string) (time.Time, error) {
	s := strings.TrimSpace(expiresAt)
	if s != "" {
		// 前端 datetime-local 控件产出 "2026-11-03T16:20"（无时区、浏览器本地时间），
		// 直接送进 time.Parse 会按 UTC 解释，中国用户会看到「到期时间早了 8 小时」。
		// 这里按服务器本地时区解析（部署机 = 用户所在地，面板正是给人看的）。
		if t, err := time.ParseInLocation("2006-01-02T15:04", s, time.Local); err == nil {
			return t, nil
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}, errors.New("expires_at must be RFC3339 or YYYY-MM-DDTHH:MM")
		}
		return t, nil
	}
	if ttlHours > 0 {
		return time.Now().Add(time.Duration(ttlHours * float64(time.Hour))), nil
	}
	return time.Time{}, nil
}

// decodeJSONBody 解 JSON 请求体；空体视为全零值（前端「清除限制」会发 {}）。
// 失败时已写好 400，调用方直接 return。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body: "+err.Error())
		return false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return true
	}
	if err := json.Unmarshal(body, dst); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// fmtLimit 日志用的额度格式（0 = 不限额）。
func fmtLimit(v float64) string {
	if !(v > 0) {
		return "unlimited"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// fmtExpiry 日志用的到期时间格式（零值 = 永不过期）。
func fmtExpiry(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Format(time.RFC3339)
}
