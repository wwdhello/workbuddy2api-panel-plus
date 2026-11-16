package server

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apikeys"
	"github.com/linguo2625469/workbuddy2api-panel/internal/auth"
	"github.com/linguo2625469/workbuddy2api-panel/internal/upstream"
)

// 本文件覆盖「面板签发的临时 SK」在网关侧的完整口径：
//   - 鉴权：临时 SK 能过 /v1/*（Bearer 与 x-api-key 两种头），过期/撤销各自 401 文案；
//   - 准入：模型白名单不命中 → 403 且**不浪费一次上游调用**，三条协议信封一致；
//   - 可见性：/v1/models 只列白名单内模型，/status 对临时 SK 一律 403；
//   - 零回归：未注入 TempKeys 时行为与引入本功能前完全一致（只认管理员密钥）。

// newTempKeyStore 构造纯内存临时 SK 仓库（path 为空 = 不落盘，测试不产生文件）。
func newTempKeyStore(t *testing.T) *apikeys.Store {
	t.Helper()
	s, err := apikeys.New("")
	if err != nil {
		t.Fatalf("apikeys.New: %v", err)
	}
	return s
}

// issueTempKey 签发一把临时 SK 并返回元数据与明文（ttl=0 = 永不过期）。
func issueTempKey(t *testing.T, s *apikeys.Store, models ...string) (apikeys.Key, string) {
	t.Helper()
	k, plain, err := s.Create("测试密钥", 0, models, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return k, plain
}

// tempKeyTestHandler 组装一个「管理员密钥 + 临时 SK 仓库 + 单 CN 号」的 handler。
// cfg 由调用方补齐 Anthropic/Codex 映射等协议相关字段。
// issueTempKeyWithRules 同 issueTempKey，但带上计费规则（空 = 不计费）。
func issueTempKeyWithRules(t *testing.T, s *apikeys.Store, rules []apikeys.PriceRule, models ...string) (apikeys.Key, string) {
	t.Helper()
	k, plain, err := s.CreateWithRules("计费测试", 0, models, "", rules)
	if err != nil {
		t.Fatalf("CreateWithRules: %v", err)
	}
	return k, plain
}

func tempKeyTestHandler(t *testing.T, store *apikeys.Store, up *upstream.Client, cfg Config) *Handler {
	t.Helper()
	cfg.Pool = testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999})
	cfg.Upstream = up
	cfg.APIKey = "secret"
	cfg.TempKeys = store
	return NewHandler(cfg)
}

// resetModelsCache 清空包级模型目录缓存（dynamicModelsCache），并在用例结束时再清一次。
// 本文件的假上游对任何路径都回聊天用 SSE/文本，模型目录探测必然失败并写入 5 分钟
// 负缓存（lastFail）；不清理的话，同包后续用例（TestModelsEndpoint 等）会落在负缓存
// 窗口里拿到空列表，看到的失败与被测逻辑毫无关系。
func resetModelsCache(t *testing.T) {
	t.Helper()
	clear := func() {
		dynamicModelsCache.Lock()
		dynamicModelsCache.ids = nil
		dynamicModelsCache.fetched = time.Time{}
		dynamicModelsCache.lastFail = time.Time{}
		dynamicModelsCache.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// openAIErrEnvelope 解析 OpenAI 错误信封（chat/responses 与 /status 共用这一形态）。
func openAIErrEnvelope(t *testing.T, body []byte) (code, msg, typ string) {
	t.Helper()
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("not an error envelope: %v body=%s", err, body)
	}
	return env.Error.Code, env.Error.Message, env.Error.Type
}

// anthropicErrEnvelope 解析 Anthropic 错误信封（error.type / error.message）。
func anthropicErrEnvelope(t *testing.T, body []byte) (typ, msg string) {
	t.Helper()
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("not an anthropic error envelope: %v body=%s", err, body)
	}
	if env.Type != "error" {
		t.Fatalf("anthropic error envelope type=%q want error", env.Type)
	}
	return env.Error.Type, env.Error.Message
}

// TestTempKeyAuthAllowsChat 临时 SK 能正常走 chat，且成功请求被累加到该密钥的用量上
// （Requests / TotalTokens / LastUsedAt）——面板「密钥」页的统计列完全依赖这三个字段。
func TestTempKeyAuthAllowsChat(t *testing.T) {
	store := newTempKeyStore(t)
	k, plain := issueTempKey(t, store)
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := tempKeyTestHandler(t, store, up, Config{})

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+plain)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}

	got, ok := store.Get(k.ID)
	if !ok {
		t.Fatal("temp key vanished from store")
	}
	if got.Requests != 1 {
		t.Errorf("Requests=%d want 1", got.Requests)
	}
	// sseOK 末帧 usage.total_tokens=2：统计口径与账号用量同一来源（上游 usage）。
	if got.TotalTokens != 2 {
		t.Errorf("TotalTokens=%d want 2", got.TotalTokens)
	}
	if got.LastUsedAt.IsZero() {
		t.Error("LastUsedAt should be set after a successful request")
	}
	// 计费分行的口径：记在「实际上游模型 + realm」下。
	if len(got.Usage) != 1 {
		t.Fatalf("Usage rows = %+v, want exactly one", got.Usage)
	}
	if got.Usage[0].Model != "cn:glm-5.2" {
		t.Errorf("usage row model = %q, want cn:glm-5.2", got.Usage[0].Model)
	}
	if got.Usage[0].Requests != 1 || got.Usage[0].TotalTokens != 2 {
		t.Errorf("usage row = %+v, want 1 request / 2 tokens", got.Usage[0])
	}
	// 未配规则 → 不计费（金额 0、行不标 billed）。
	if got.BilledCredit != 0 || got.Usage[0].Billed {
		t.Errorf("unpriced key must not be billed: credit=%v billed=%v", got.BilledCredit, got.Usage[0].Billed)
	}
}

// TestTempKeyChatBillingByModel 端到端核对「按模型计费」：
// 命中规则的模型按单价累加金额，未命中的只计用量（金额 0）。
// 跑在真实 handler 链路上（而不是直接调 store.Record），是为了防止
// 「统计在链路里没接上」这类 bug：单元测试全绿、生产上金额恒为 0。
func TestTempKeyChatBillingByModel(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	// sseOK 的 usage：prompt=1 completion=1 total=2。
	// 单价按 1M 计：输入 2000000 / 1M、输出 1000000 / 1M、每请求 0.5
	k, plain := issueTempKeyWithRules(t, store, []apikeys.PriceRule{{
		Model: "cn:glm-5.2", PromptPer1M: 2_000_000, CompletionPer1M: 1_000_000, PerRequest: 0.5,
	}})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := tempKeyTestHandler(t, store, up, Config{})

	post := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+plain)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := post("glm-5.2"); rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	got, _ := store.Get(k.ID)
	// 1 token 输入 × 2.0 + 1 token 输出 × 1.0 + 每请求 0.5 = 3.5
	if want := 3.5; math.Abs(got.BilledCredit-want) > 1e-9 {
		t.Fatalf("BilledCredit = %v, want %v", got.BilledCredit, want)
	}
	if len(got.Usage) != 1 || !got.Usage[0].Billed {
		t.Fatalf("usage rows = %+v, want one billed row", got.Usage)
	}
	if math.Abs(got.Usage[0].BilledCredit-got.BilledCredit) > 1e-9 {
		t.Fatalf("row credit %v != key credit %v", got.Usage[0].BilledCredit, got.BilledCredit)
	}

	// 同一把密钥请一个没配单价的模型：计用量、不计费。
	if rec := post("deepseek-v4.1-flash"); rec.Code != http.StatusOK {
		t.Fatalf("second call code=%d body=%s", rec.Code, rec.Body)
	}
	got2, _ := store.Get(k.ID)
	if want := 3.5; math.Abs(got2.BilledCredit-want) > 1e-9 {
		t.Fatalf("unpriced model must not add credit: %v, want %v", got2.BilledCredit, want)
	}
	if got2.Requests != 2 {
		t.Fatalf("both requests must be counted, got %d", got2.Requests)
	}
	var sawUnpriced bool
	for _, row := range got2.Usage {
		if row.Model == "cn:deepseek-v4.1-flash" {
			sawUnpriced = true
			if row.Billed || row.BilledCredit != 0 {
				t.Fatalf("unpriced row should not be billed: %+v", row)
			}
		}
	}
	if !sawUnpriced {
		t.Fatalf("missing usage row for the unpriced model: %+v", got2.Usage)
	}
}

// TestTempKeyChatBillingFallbackRule 兜底规则（Model 为空）只在没命中具体规则时生效。
// 这是最容易写反的一段：兜底规则若优先，所有模型都会按兜底价结算。
func TestTempKeyChatBillingFallbackRule(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	k, plain := issueTempKeyWithRules(t, store, []apikeys.PriceRule{
		{Model: "", PromptPer1M: 1_000_000},           // 兜底：每 1M 输入 1.0
		{Model: "cn:glm-5.2", PromptPer1M: 3_000_000}, // 具体：每 1M 输入 3.0
	})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := tempKeyTestHandler(t, store, up, Config{})

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+plain)
	h.ServeHTTP(httptest.NewRecorder(), req)

	got, _ := store.Get(k.ID)
	// 具体规则生效：1 token 输入 × 3 = 3（兜底抢位会得到 1）
	if want := 3.0; math.Abs(got.BilledCredit-want) > 1e-9 {
		t.Fatalf("BilledCredit = %v, want %v (fallback rule must not win)", got.BilledCredit, want)
	}
}

// TestTempKeyBillingSkipsFailedRequest 失败请求不计费也不计数：重试产生的 5xx
// 不能算到使用者账上。
func TestTempKeyBillingSkipsFailedRequest(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	k, plain := issueTempKeyWithRules(t, store, []apikeys.PriceRule{{Model: "", PerRequest: 1}})
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		return 500, `{"error":{"message":"boom"}}`, false
	})
	h := tempKeyTestHandler(t, store, up, Config{})

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+plain)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code < 400 {
		t.Fatalf("expected failure, got %d", rec.Code)
	}

	got, _ := store.Get(k.ID)
	if got.Requests != 0 || got.BilledCredit != 0 {
		t.Fatalf("failed request must not be billed: %+v", got)
	}
}

// TestTempKeyExpiredAndRevoked 过期与撤销分开给文案，且 Anthropic 头（x-api-key）同判。
// 混成一句 invalid api key 会让使用者反复重试；分开后对方能直接找管理员续期/问原因。
func TestTempKeyExpiredAndRevoked(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	k, plain := issueTempKey(t, store)
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, anthropicSSEText, true })
	h := tempKeyTestHandler(t, store, up, Config{AnthropicDefaultModel: "glm-5.2"})

	// chat 请求（Bearer）
	chatReq := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+plain)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if err := store.ExpireNow(k.ID); err != nil {
		t.Fatalf("ExpireNow: %v", err)
	}
	rec := chatReq()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired: code=%d want 401 body=%s", rec.Code, rec.Body)
	}
	if _, msg, _ := openAIErrEnvelope(t, rec.Body.Bytes()); !strings.Contains(msg, "expired") {
		t.Errorf("expired message=%q should mention expiry", msg)
	}

	// Anthropic 原生端点：Anthropic SDK 发 x-api-key，同一把过期密钥同样拒绝，
	// 但错误信封必须是 Anthropic 形态（否则 SDK 解析失败，报错信息全丢）。
	msgReq := httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("x-api-key", plain)
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/messages expired: code=%d want 401 body=%s", msgRec.Code, msgRec.Body)
	}
	if typ, m := anthropicErrEnvelope(t, msgRec.Body.Bytes()); typ != "authentication_error" || !strings.Contains(m, "expired") {
		t.Errorf("/v1/messages expired: type=%q msg=%q", typ, m)
	}

	if err := store.Revoke(k.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	rec = chatReq()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked: code=%d want 401 body=%s", rec.Code, rec.Body)
	}
	code, msg, _ := openAIErrEnvelope(t, rec.Body.Bytes())
	if code != "invalid_api_key" || !strings.Contains(msg, "revoked") {
		t.Errorf("revoked: code=%q msg=%q", code, msg)
	}

	// 管理员密钥不受临时 SK 状态影响（同一实例共用 auth 层）。
	adminReq := httptest.NewRequest("GET", "/v1/models", nil)
	adminReq.Header.Set("Authorization", "Bearer secret")
	adminRec := httptest.NewRecorder()
	h.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin key: code=%d body=%s", adminRec.Code, adminRec.Body)
	}
}

// TestTempKeyModelNotAllowedChat 白名单不命中 → 403 且**零上游调用**：
// 先占一次账号在途名额再被拒，既浪费并发额度，也会让用量账本多一次无意义失败。
func TestTempKeyModelNotAllowedChat(t *testing.T) {
	store := newTempKeyStore(t)
	k, plain := issueTempKey(t, store, "cn:deepseek*")
	var calls int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		atomic.AddInt32(&calls, 1)
		return 200, sseOK, true
	})
	h := tempKeyTestHandler(t, store, up, Config{})

	chat := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+plain)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := chat("glm-5.2")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied model: code=%d want 403 body=%s", rec.Code, rec.Body)
	}
	if code, msg, _ := openAIErrEnvelope(t, rec.Body.Bytes()); code != "model_not_allowed" || !strings.Contains(msg, "glm-5.2") {
		t.Errorf("denied model: code=%q msg=%q", code, msg)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("upstream calls=%d want 0 (must reject before picking an account)", got)
	}
	if got, _ := store.Get(k.ID); got.Requests != 0 {
		t.Errorf("Requests=%d want 0 (denied requests must not be billed to the key)", got.Requests)
	}

	// 通配前缀命中（"cn:deepseek*" 覆盖 cn:deepseek-v4-flash）。
	if rec := chat("deepseek-v4-flash"); rec.Code != http.StatusOK {
		t.Fatalf("allowed model: code=%d body=%s", rec.Code, rec.Body)
	}
}

// TestTempKeyModelNotAllowedBridges 白名单在 Anthropic / Responses 桥接上同口径：
// 桥接把 chatCompletions 的 OpenAI 错误信封再翻译一次（403 → permission_error），
// 客户端拿到的是各自协议的「无权限」而不是玄学的 500。
func TestTempKeyModelNotAllowedBridges(t *testing.T) {
	store := newTempKeyStore(t)
	_, plain := issueTempKey(t, store, "cn:gemini-*")
	var calls int32
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		atomic.AddInt32(&calls, 1)
		return 200, anthropicSSEText, true
	})
	h := tempKeyTestHandler(t, store, up, Config{
		AnthropicDefaultModel: "glm-5.2",
		CodexDefaultModel:     "glm-5.2",
	})

	// Anthropic：claude-* 映射到 glm-5.2（cn），白名单只给 gemini* → 403。
	msgReq := httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("Authorization", "Bearer "+plain)
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusForbidden {
		t.Fatalf("/v1/messages: code=%d want 403 body=%s", msgRec.Code, msgRec.Body)
	}
	if typ, msg := anthropicErrEnvelope(t, msgRec.Body.Bytes()); typ != "permission_error" || !strings.Contains(msg, "glm-5.2") {
		t.Errorf("/v1/messages: type=%q msg=%q", typ, msg)
	}

	// Responses（Codex）：gpt-5-codex 兜底映射到 glm-5.2 → 同样 403 permission_error。
	respReq := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hi"}`))
	respReq.Header.Set("Authorization", "Bearer "+plain)
	respRec := httptest.NewRecorder()
	h.ServeHTTP(respRec, respReq)
	if respRec.Code != http.StatusForbidden {
		t.Fatalf("/v1/responses: code=%d want 403 body=%s", respRec.Code, respRec.Body)
	}
	if _, _, typ := openAIErrEnvelope(t, respRec.Body.Bytes()); typ != "permission_error" {
		t.Errorf("/v1/responses: type=%q want permission_error (body=%s)", typ, respRec.Body)
	}

	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("upstream calls=%d want 0", got)
	}
}

// TestTempKeyModelsFilteredAndStatusForbidden 可见性边界：
//   - /v1/models 对临时 SK 只列白名单内的模型（客户端普遍「先查列表再选模型」，
//     列出不可用的只会让使用者点下去撞 403）；管理员看到全量；
//   - /status 是账号池运维视图（余额/积分/模型锁），临时 SK 一律 403。
func TestTempKeyModelsFilteredAndStatusForbidden(t *testing.T) {
	resetModelsCache(t)

	const catalog = `{"code":0,"data":{"models":[{"id":"dyn-model-a"},{"id":"dyn-model-b"},{"id":"glm-9.9"}],` +
		`"agents":[{"name":"cli","models":["dyn-model-a","dyn-model-b","glm-9.9"]}]}}`
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, catalog, false })
	store := newTempKeyStore(t)
	_, plain := issueTempKey(t, store, "cn:dyn-model-a")
	h := tempKeyTestHandler(t, store, up, Config{})

	get := func(path, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := get("/v1/models", plain)
	if rec.Code != http.StatusOK {
		t.Fatalf("temp key /v1/models: code=%d body=%s", rec.Code, rec.Body)
	}
	var tempList struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tempList); err != nil {
		t.Fatalf("decode temp models: %v", err)
	}
	if len(tempList.Data) != 1 || tempList.Data[0]["id"] != "cn:dyn-model-a" {
		t.Fatalf("temp key should only see its whitelist, got %v", tempList.Data)
	}

	rec = get("/v1/models", "secret")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin /v1/models: code=%d body=%s", rec.Code, rec.Body)
	}
	var adminList struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &adminList); err != nil {
		t.Fatalf("decode admin models: %v", err)
	}
	if len(adminList.Data) != 3 {
		t.Fatalf("admin should see the full catalog (3), got %d: %v", len(adminList.Data), adminList.Data)
	}

	if rec := get("/status", plain); rec.Code != http.StatusForbidden {
		t.Fatalf("temp key /status: code=%d want 403 body=%s", rec.Code, rec.Body)
	} else if code, _, _ := openAIErrEnvelope(t, rec.Body.Bytes()); code != "forbidden" {
		t.Errorf("temp key /status: code=%q want forbidden", code)
	}
	if rec := get("/status", "secret"); rec.Code != http.StatusOK {
		t.Fatalf("admin /status: code=%d body=%s", rec.Code, rec.Body)
	}
}

// TestTempKeyNoStoreBehavesAsBefore 未注入 TempKeys（老配置/裸用）时零回归：
// sk- 前缀的随机串依旧 401，管理员密钥照常放行。
func TestTempKeyNoStoreBehavesAsBefore(t *testing.T) {
	resetModelsCache(t)
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := NewHandler(Config{
		Pool:     testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999}),
		Upstream: up,
		APIKey:   "secret",
	})

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-anything")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("random sk- key without store: code=%d want 401", rec.Code)
	}

	adminReq := httptest.NewRequest("GET", "/v1/models", nil)
	adminReq.Header.Set("Authorization", "Bearer secret")
	adminRec := httptest.NewRecorder()
	h.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin key: code=%d body=%s", adminRec.Code, adminRec.Body)
	}
}

// TestTempKeyBalanceExhausted 余额用尽 → 402（不是 401）。
//
// 为什么必须是 402 而不是 401：密钥本身有效，缺的是额度。混成 401 会让客户端
// 以为密钥失效而去重签，问题反而更糟；402 + insufficient_quota 是 OpenAI 语义里
// 「可充值解决」的标准信号。三种协议的信封各自对齐（Anthropic 用
// invalid_request_error，其官方对余额不足也是这个 type）。
func TestTempKeyBalanceExhausted(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	// sseOK 的用量是 1 输入 / 1 输出，按下面的价目表正好每次 3.5 元；
	// 上限设成 3.5 即「调用一次后刚好用尽」，不用等第二次才断言。
	k, plain, err := store.CreateWith(apikeys.Spec{
		Name: "限额",
		PriceRules: []apikeys.PriceRule{{
			Model: "cn:glm-5.2", PromptPer1M: 2_000_000, CompletionPer1M: 1_000_000, PerRequest: 0.5,
		}},
		CreditLimit: 3.5,
	})
	if err != nil {
		t.Fatalf("CreateWith: %v", err)
	}
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := tempKeyTestHandler(t, store, up, Config{AnthropicDefaultModel: "glm-5.2"})

	chat := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+plain)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 第一次：额度够 → 正常放行，账上花掉 3.5。
	if rec := chat(); rec.Code != http.StatusOK {
		t.Fatalf("first call: code=%d body=%s", rec.Code, rec.Body)
	}
	if got, _ := store.Get(k.ID); !got.Exhausted() {
		t.Fatalf("key should be exhausted after spending the whole limit: %+v", got)
	}

	// 第二次：余额为 0 → 402 insufficient_quota，且文案指向「找管理员充值」。
	rec := chat()
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("exhausted key: code=%d want 402 body=%s", rec.Code, rec.Body)
	}
	code, msg, _ := openAIErrEnvelope(t, rec.Body.Bytes())
	if code != "insufficient_quota" || !strings.Contains(msg, "balance") {
		t.Errorf("exhausted key: code=%q msg=%q", code, msg)
	}
	// 被拒的请求不该再记账（否则余额会一直往下走、充值后也对不上）。
	if got, _ := store.Get(k.ID); got.Requests != 1 {
		t.Errorf("rejected request must not be billed: Requests=%d want 1", got.Requests)
	}

	// Anthropic 原生端点（x-api-key）：同样 402，但信封是 Anthropic 形态，
	// 且 error.type 必须是 invalid_request_error（402 若落到 api_error，
	// SDK 会当成服务端故障自动重试，而余额问题重试一万次也不会变好）。
	msgReq := httptest.NewRequest("POST", "/v1/messages",
		strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("x-api-key", plain)
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusPaymentRequired {
		t.Fatalf("/v1/messages: code=%d want 402 body=%s", msgRec.Code, msgRec.Body)
	}
	if typ, m := anthropicErrEnvelope(t, msgRec.Body.Bytes()); typ != "invalid_request_error" || !strings.Contains(m, "balance") {
		t.Errorf("/v1/messages: type=%q msg=%q", typ, m)
	}

	// /v1/models 也一并拒绝：一把已停用的密钥不该还能拿模型清单，否则使用者会
	// 以为只是某个模型不可用，继续换模型重试。
	modelsReq := httptest.NewRequest("GET", "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+plain)
	modelsRec := httptest.NewRecorder()
	h.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusPaymentRequired {
		t.Fatalf("/v1/models with exhausted key: code=%d want 402 body=%s", modelsRec.Code, modelsRec.Body)
	}

	// 充值后立即恢复（同一 store，无需重启）：加 3.5 → 上限 7，已用 3.5，还剩 3.5。
	if err := store.TopUp(k.ID, 3.5); err != nil {
		t.Fatalf("TopUp: %v", err)
	}
	if rec := chat(); rec.Code != http.StatusOK {
		t.Fatalf("after topup: code=%d body=%s", rec.Code, rec.Body)
	}

	// 管理员密钥不受任何临时 SK 余额影响（鉴权层先认管理员密钥）。
	adminReq := httptest.NewRequest("GET", "/v1/models", nil)
	adminReq.Header.Set("Authorization", "Bearer secret")
	adminRec := httptest.NewRecorder()
	h.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin key should be unaffected: code=%d body=%s", adminRec.Code, adminRec.Body)
	}
}

// TestTempKeyUnlimitedNeverBlocked 没设上限（credit_limit 缺省 0）的密钥，即使
// 已经消费了远超一个「看起来像上限」的金额，也永远不会被 402 拦下——这是老数据
// 的零回归底线。
func TestTempKeyUnlimitedNeverBlocked(t *testing.T) {
	resetModelsCache(t)
	store := newTempKeyStore(t)
	k, plain := issueTempKeyWithRules(t, store, []apikeys.PriceRule{{Model: "", PerRequest: 1}})
	up := newFakeUpstream(t, func(string) (int, string, bool) { return 200, sseOK, true })
	h := tempKeyTestHandler(t, store, up, Config{})

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"glm-5.2","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+plain)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("unlimited key call %d: code=%d body=%s", i, rec.Code, rec.Body)
		}
	}
	got, _ := store.Get(k.ID)
	if got.CreditLimit != 0 || got.Exhausted() {
		t.Fatalf("unlimited key must stay unlimited: %+v", got)
	}
	if got.BilledCredit < 3 {
		t.Fatalf("billing should still accumulate without a limit: %v", got.BilledCredit)
	}
}
