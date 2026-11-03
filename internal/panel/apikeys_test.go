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
