package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apikeys"
)

// 本文件覆盖面板「密钥」页的后端契约（internal/panel/apikeys.go）：
// 签发 → 列表 → 改期/改白名单 → 撤销 → 恢复 → 立即到期 → 删除。
//
// 最关键的两条不变量：
//  1. 明文只在创建响应里出现一次，列表接口永不回显（服务端只存 SHA-256）；
//  2. 面板上的每个管理动作都直接改内存表，网关下一个请求即时生效（共享同一
//     *apikeys.Store 实例）。

// doPanel 以管理员身份发一次面板 API 请求（面板鉴权只认 Bearer 管理员密钥）。
func doPanel(t *testing.T, p *Panel, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, r)
	return rec
}

// decodeKey 解析单条密钥记录（用于 create/update 的 record 字段）。
func decodeKey(t *testing.T, raw json.RawMessage) apikeys.Key {
	t.Helper()
	var k apikeys.Key
	if err := json.Unmarshal(raw, &k); err != nil {
		t.Fatalf("decode key record: %v raw=%s", err, raw)
	}
	return k
}

// TestAPIKeysLifecycle 签发 → 列表 → 撤销 → 恢复 → 到期 → 删除的完整链路。
func TestAPIKeysLifecycle(t *testing.T) {
	store, err := apikeys.New("") // 纯内存：测试不产生文件
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	// 1) 签发：响应带明文 + record；明文必须以 sk- 开头。
	rec := doPanel(t, p, "POST", "/panel/api/apikeys",
		`{"name":"张三","ttl_hours":24,"models":["cn:glm-5.2","cn:deepseek*"],"note":"外包"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		OK     bool            `json:"ok"`
		Key    string          `json:"key"`
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if !created.OK || !strings.HasPrefix(created.Key, "sk-") {
		t.Fatalf("create should return a plaintext sk- key, got %+v", created)
	}
	plain := created.Key
	key := decodeKey(t, created.Record)
	if key.ID == "" || key.Name != "张三" || key.Note != "外包" {
		t.Fatalf("create record = %+v", key)
	}
	if len(key.Models) != 2 {
		t.Fatalf("models = %v, want 2 entries", key.Models)
	}
	if key.ExpiresAt.IsZero() || !key.ExpiresAt.After(time.Now().Add(23*time.Hour)) {
		t.Fatalf("ttl_hours=24 should expire ~24h later, got %v", key.ExpiresAt)
	}

	// 2) 列表：带状态字段，且**绝不**含明文（连 key 字段都不该存在）。
	rec = doPanel(t, p, "GET", "/panel/api/apikeys", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code=%d body=%s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, plain) {
		t.Fatal("list response must never echo the plaintext key")
	}
	var listed struct {
		Keys []struct {
			apikeys.Key
			Status string `json:"status"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed.Keys) != 1 || listed.Keys[0].ID != key.ID || listed.Keys[0].Status != "active" {
		t.Fatalf("list = %+v", listed.Keys)
	}
	if strings.Contains(body, `"key"`) {
		t.Fatalf("list payload must not contain a \"key\" field: %s", body)
	}

	// 3) 撤销 → 状态 revoked；网关侧同步失效（同一个 store）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/revoke", ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke: code=%d body=%s", rec.Code, rec.Body)
	}
	if _, err := store.Lookup(plain); err != apikeys.ErrRevoked {
		t.Fatalf("revoked key should fail Lookup with ErrRevoked, got %v", err)
	}

	// 4) 恢复 → 重新可用。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/restore", ""); rec.Code != http.StatusOK {
		t.Fatalf("restore: code=%d body=%s", rec.Code, rec.Body)
	}
	if _, err := store.Lookup(plain); err != nil {
		t.Fatalf("restored key should be usable again: %v", err)
	}

	// 5) 改期 + 改白名单（编辑弹窗的两个动作），改后即可查询到新值。
	rec = doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update",
		`{"models":["global:glm-5.2"],"expires_at":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: code=%d body=%s", rec.Code, rec.Body)
	}
	after, ok := store.Get(key.ID)
	if !ok {
		t.Fatal("key vanished after update")
	}
	if len(after.Models) != 1 || after.Models[0] != "global:glm-5.2" {
		t.Fatalf("models after update = %v", after.Models)
	}
	// expires_at 空串 = 永不过期（前端「清空到期时间」正是这个语义）。
	if !after.ExpiresAt.IsZero() {
		t.Fatalf("empty expires_at should clear expiry (never expire), got %v", after.ExpiresAt)
	}

	// 6) 立即到期（手动到期）→ 网关侧 Lookup 报 ErrExpired。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/expire", ""); rec.Code != http.StatusOK {
		t.Fatalf("expire: code=%d body=%s", rec.Code, rec.Body)
	}
	if _, err := store.Lookup(plain); err != apikeys.ErrExpired {
		t.Fatalf("expired key should fail Lookup with ErrExpired, got %v", err)
	}

	// 7) 删除 → 列表清空，且明文彻底不可用（不是「过期」而是「不存在」）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/delete", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: code=%d body=%s", rec.Code, rec.Body)
	}
	if _, ok := store.Get(key.ID); ok {
		t.Fatal("key should be removed after delete")
	}
	if _, err := store.Lookup(plain); err != apikeys.ErrUnknown {
		t.Fatalf("deleted key should fail Lookup with ErrUnknown, got %v", err)
	}
}

// TestAPIKeysValidationAndErrors 边界：非法到期时间 → 400；未知 id → 404；
// 未注入 store → 501（面板明确「本实例没开这个功能」而不是显示空表）。
func TestAPIKeysValidationAndErrors(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	// 过去的到期时间：签发没有意义，直接 400。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys", `{"name":"x","expires_at":"2020-01-02T03:04"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("past expires_at: code=%d want 400 body=%s", rec.Code, rec.Body)
	}
	// 格式错误。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys", `{"name":"x","expires_at":"明天"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad expires_at: code=%d want 400 body=%s", rec.Code, rec.Body)
	}
	// 非法 JSON。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys", `{oops`); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json: code=%d want 400 body=%s", rec.Code, rec.Body)
	}
	// 未知 id。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/k_nope/revoke", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id revoke: code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/k_nope/update", `{"models":["x"]}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id update: code=%d want 404 body=%s", rec.Code, rec.Body)
	}

	// 未注入 store：501（前端据此提示功能未启用）。
	bare := New(Config{Version: "test", APIKey: "test-key"})
	if rec := doPanel(t, bare, "GET", "/panel/api/apikeys", ""); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no store list: code=%d want 501 body=%s", rec.Code, rec.Body)
	}
	if rec := doPanel(t, bare, "POST", "/panel/api/apikeys", `{"name":"x"}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no store create: code=%d want 501 body=%s", rec.Code, rec.Body)
	}

	// 面板鉴权：没有管理员密钥进不来（临时 SK 也进不来——面板只认 Bearer 管理员密钥）。
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/panel/api/apikeys", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list: code=%d want 401", rec.Code)
	}
}

// TestAPIKeysCreateWithoutExpiry 不传 ttl/expires_at = 永不过期；白名单缺省 = 不限。
func TestAPIKeysCreateWithoutExpiry(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	rec := doPanel(t, p, "POST", "/panel/api/apikeys", `{"name":""}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		Key    string          `json:"key"`
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	key := decodeKey(t, created.Record)
	if !key.ExpiresAt.IsZero() {
		t.Fatalf("no ttl should mean never expire, got %v", key.ExpiresAt)
	}
	if len(key.Models) != 0 {
		t.Fatalf("no models should mean unrestricted, got %v", key.Models)
	}
	if key.Name == "" {
		t.Fatal("empty name should fall back to a default label")
	}
	// 空体（前端「清除限制」场景）也不该 400。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", ""); rec.Code != http.StatusOK {
		t.Fatalf("update with empty body: code=%d want 200 body=%s", rec.Code, rec.Body)
	}
}

// TestAPIKeysPriceRules 计费规则的面板契约：签发时带上、列表透出、
// update 的「缺省 = 不改 / [] = 清空」语义。
//
// update 的边界是重点：若用值类型接收 price_rules，前端只改到期时间
// 就会把整张价目表静默抹掉，而这种事只会在「下个月对账」时被发现。
func TestAPIKeysPriceRules(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	rec := doPanel(t, p, "POST", "/panel/api/apikeys",
		`{"name":"审计","price_rules":[`+
			`{"model":"cn:glm-5.2","prompt_per_1m":3,"completion_per_1m":15},`+
			`{"model":"","per_request":0.01}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		Key    string          `json:"key"`
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	key := decodeKey(t, created.Record)
	if len(key.PriceRules) != 2 || key.PriceRules[0].Model != "cn:glm-5.2" {
		t.Fatalf("price rules after create = %+v", key.PriceRules)
	}

	// 列表必须透出规则（前端「金额」列依赖它判断是否计费）。
	rec = doPanel(t, p, "GET", "/panel/api/apikeys", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code=%d body=%s", rec.Code, rec.Body)
	}
	var listBody struct {
		Keys []struct {
			ID           string              `json:"id"`
			PriceRules   []apikeys.PriceRule `json:"price_rules"`
			BilledCredit float64             `json:"billed_credit"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listBody.Keys) != 1 || len(listBody.Keys[0].PriceRules) != 2 {
		t.Fatalf("list price rules = %+v", listBody.Keys)
	}

	// update 不带 price_rules → 不改。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", `{"expires_at":""}`); rec.Code != http.StatusOK {
		t.Fatalf("update: code=%d body=%s", rec.Code, rec.Body)
	}
	after, _ := store.Get(key.ID)
	if len(after.PriceRules) != 2 {
		t.Fatalf("omitted price_rules must not clear them, got %+v", after.PriceRules)
	}

	// 显式 price_rules:[] → 清空（改为不计费）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", `{"price_rules":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("clear rules: code=%d body=%s", rec.Code, rec.Body)
	}
	after, _ = store.Get(key.ID)
	if len(after.PriceRules) != 0 {
		t.Fatalf("empty array must clear rules, got %+v", after.PriceRules)
	}

	// 负价在面板侧就被归零（不报错：输入手误不该让整次保存失败）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update",
		`{"price_rules":[{"model":"x","prompt_per_1m":-5}]}`); rec.Code != http.StatusOK {
		t.Fatalf("negative price: code=%d body=%s", rec.Code, rec.Body)
	}
	after, _ = store.Get(key.ID)
	if len(after.PriceRules) != 1 || after.PriceRules[0].PromptPer1M != 0 {
		t.Fatalf("negative price must clamp to 0, got %+v", after.PriceRules)
	}
}

// TestAPIKeyUsageEndpoint 用量明细端点：正常返回按金额倒序的行，
// 未知 id → 404，未开功能 → 501。
func TestAPIKeyUsageEndpoint(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	rec := doPanel(t, p, "POST", "/panel/api/apikeys", `{"name":"u","price_rules":[{"model":"","per_request":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	key := decodeKey(t, created.Record)

	// 造两条用量：cn:a 金额更高，应排在前面。
	store.Record(key.ID, apikeys.Delta{Realm: "cn", Model: "a", PromptTokens: 10, TotalTokens: 10})
	store.Record(key.ID, apikeys.Delta{Realm: "cn", Model: "b", PromptTokens: 10, TotalTokens: 10})
	store.Record(key.ID, apikeys.Delta{Realm: "cn", Model: "b", PromptTokens: 10, TotalTokens: 10})

	rec = doPanel(t, p, "GET", "/panel/api/apikeys/"+key.ID+"/usage", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage: code=%d body=%s", rec.Code, rec.Body)
	}
	var body struct {
		Models []apikeys.ModelUsage `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode usage: %v", err)
	}
	if len(body.Models) != 2 {
		t.Fatalf("usage rows = %+v", body.Models)
	}
	if body.Models[0].Model != "cn:b" || body.Models[0].Requests != 2 {
		t.Fatalf("higher spend should sort first, got %+v", body.Models)
	}
	if body.Models[0].BilledCredit <= body.Models[1].BilledCredit {
		t.Fatalf("sort by billed credit failed: %+v", body.Models)
	}

	if rec := doPanel(t, p, "GET", "/panel/api/apikeys/k_nope/usage", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id: code=%d want 404", rec.Code)
	}
	bare := New(Config{Version: "test", APIKey: "test-key"})
	if rec := doPanel(t, bare, "GET", "/panel/api/apikeys/k_x/usage", ""); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no store: code=%d want 501", rec.Code)
	}
}

// TestAPIKeysCreditLimit 余额上限的面板契约：签发带上、列表透出
// （credit_limit / spent / remaining 三个键）、update 的「缺省 = 不改 / 0 = 取消」
// 语义，以及用尽后状态变成 exhausted。
//
// update 的边界是重点：若 credit_limit 用值类型接收，前端只改到期时间就会把上限
// 静默清成 0（= 取消限额），而这种事故只会在「下个月发现有人白用了一个月」时暴露。
func TestAPIKeysCreditLimit(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	rec := doPanel(t, p, "POST", "/panel/api/apikeys",
		`{"name":"限额用户","credit_limit":10,"price_rules":[{"model":"","per_request":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		Key    string          `json:"key"`
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	key := decodeKey(t, created.Record)
	if key.CreditLimit != 10 {
		t.Fatalf("create record CreditLimit = %v, want 10", key.CreditLimit)
	}

	// 列表必须透出三个键：credit_limit（上限）、spent（已消费）、remaining（剩余）。
	// 前端的「余额」列只读这三个，不再拿 billed_credit 自己换算。
	rec = doPanel(t, p, "GET", "/panel/api/apikeys", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: code=%d body=%s", rec.Code, rec.Body)
	}
	var listBody struct {
		Keys []struct {
			ID          string   `json:"id"`
			CreditLimit float64  `json:"credit_limit"`
			Spent       float64  `json:"spent"`
			Remaining   *float64 `json:"remaining"`
			Status      string   `json:"status"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listBody.Keys) != 1 {
		t.Fatalf("list keys = %+v", listBody.Keys)
	}
	if got := listBody.Keys[0]; got.CreditLimit != 10 || got.Spent != 0 ||
		got.Remaining == nil || *got.Remaining != 10 || got.Status != "active" {
		t.Fatalf("fresh key row = %+v", got)
	}

	// update 不带 credit_limit → 不改（不能因为「只改名字」就把上限清掉）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", `{"note":"改备注"}`); rec.Code != http.StatusOK {
		t.Fatalf("update note: code=%d body=%s", rec.Code, rec.Body)
	}
	if after, _ := store.Get(key.ID); after.CreditLimit != 10 {
		t.Fatalf("omitted credit_limit must not clear it, got %v", after.CreditLimit)
	}

	// 花掉 10（PerRequest=1 × 10 次）→ 恰好用尽，列表状态变 exhausted。
	for i := 0; i < 10; i++ {
		store.Record(key.ID, apikeys.Delta{Realm: "cn", Model: "m"})
	}
	rec = doPanel(t, p, "GET", "/panel/api/apikeys", "")
	var exhausted struct {
		Keys []struct {
			Status    string   `json:"status"`
			Spent     float64  `json:"spent"`
			Remaining *float64 `json:"remaining"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &exhausted); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if got := exhausted.Keys[0]; got.Status != "exhausted" || got.Spent != 10 ||
		got.Remaining == nil || *got.Remaining != 0 {
		t.Fatalf("exhausted key row = %+v", got)
	}

	// 显式 credit_limit:0 → 取消限额，状态回到 active（充值/提额的反向操作）。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", `{"credit_limit":0}`); rec.Code != http.StatusOK {
		t.Fatalf("clear limit: code=%d body=%s", rec.Code, rec.Body)
	}
	rec = doPanel(t, p, "GET", "/panel/api/apikeys", "")
	var cleared struct {
		Keys []struct {
			CreditLimit float64  `json:"credit_limit"`
			Remaining   *float64 `json:"remaining"`
			Status      string   `json:"status"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cleared); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	// 不限额的密钥 remaining 必须是 null（前端据此显示「不限额」），而不是 0——
	// 0 会被画进进度条，看起来像「额度用光了」。
	if got := cleared.Keys[0]; got.CreditLimit != 0 || got.Remaining != nil || got.Status != "active" {
		t.Fatalf("unlimited row = %+v", got)
	}

	// 负上限在面板侧归零（= 不限额），不报错：输入手误不该让整次保存失败。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/update", `{"credit_limit":-5}`); rec.Code != http.StatusOK {
		t.Fatalf("negative limit: code=%d body=%s", rec.Code, rec.Body)
	}
	if after, _ := store.Get(key.ID); after.CreditLimit != 0 {
		t.Fatalf("negative limit must clamp to 0, got %v", after.CreditLimit)
	}
}

// TestAPIKeyTopUp 充值端点：加增量（不是覆盖），非法数额 400，未知 id 404，
// 未开功能 501，且充值后密钥立刻恢复可用。
func TestAPIKeyTopUp(t *testing.T) {
	store, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	p := New(Config{Version: "test", APIKey: "test-key", TempKeys: store})

	rec := doPanel(t, p, "POST", "/panel/api/apikeys",
		`{"name":"充值用户","credit_limit":1,"price_rules":[{"model":"","per_request":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: code=%d body=%s", rec.Code, rec.Body)
	}
	var created struct {
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	key := decodeKey(t, created.Record)

	// 花光上限 → exhausted。
	store.Record(key.ID, apikeys.Delta{Realm: "cn", Model: "m"})
	if after, _ := store.Get(key.ID); !after.Exhausted() {
		t.Fatalf("key should be exhausted: %+v", after)
	}

	// 充值 5：上限 1 + 5 = 6，已用仍是 1 → 剩余 5，状态回到 active。
	rec = doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/topup", `{"amount":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("topup: code=%d body=%s", rec.Code, rec.Body)
	}
	var topped struct {
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &topped); err != nil {
		t.Fatalf("decode topup: %v", err)
	}
	after := decodeKey(t, topped.Record)
	if after.CreditLimit != 6 || after.BilledCredit != 1 {
		t.Fatalf("topup must raise the limit and keep spend: %+v", after)
	}
	if view := newAPIKeyView(after, time.Now()); view.Status != "active" {
		t.Fatalf("topped-up key status = %q, want active", view.Status)
	}

	// 非法数额：0 / 负 / 空体一律 400（充值 0 元不是「什么都不做」，是调用方算错了）。
	for _, body := range []string{`{"amount":0}`, `{"amount":-3}`, `{}`} {
		if rec := doPanel(t, p, "POST", "/panel/api/apikeys/"+key.ID+"/topup", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("topup %s: code=%d want 400 body=%s", body, rec.Code, rec.Body)
		}
	}

	// 未知 id → 404；未开功能 → 501。
	if rec := doPanel(t, p, "POST", "/panel/api/apikeys/k_nope/topup", `{"amount":1}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id topup: code=%d want 404 body=%s", rec.Code, rec.Body)
	}
	bare := New(Config{Version: "test", APIKey: "test-key"})
	if rec := doPanel(t, bare, "POST", "/panel/api/apikeys/k_x/topup", `{"amount":1}`); rec.Code != http.StatusNotImplemented {
		t.Fatalf("no store topup: code=%d want 501 body=%s", rec.Code, rec.Body)
	}
}
