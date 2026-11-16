// 临时 SK（面板签发的用户级密钥）在网关侧的鉴权与模型准入。
//
// 两层密钥模型（见 internal/apikeys 包注释）：
//   - 管理员密钥（config.json 的 api_key）：能进 /panel/，能调全部模型；
//   - 临时 SK：只能在 /v1/* 上使用，可设到期、可撤销、可限模型，不能进后台。
//
// 为什么把鉴权收敛到这里：/v1/chat/completions、/v1/responses、/v1/messages、
// /v1/models、/status 各有一个包装函数，若每处各写一遍「先比主密钥、再查临时表」，
// 迟早出现「某条路径忘了查临时表」或「某条路径忘了拒临时表」的漏子。这里只留
// 一个 authenticate，包装函数只决定错误信封长什么样（OpenAI / Anthropic）。
package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/linguo2625469/workbuddy2api-panel/internal/apikeys"
	"github.com/linguo2625469/workbuddy2api-panel/internal/httpauth"
)

// tempKeyCtxKey 临时 SK 在请求上下文里的键（零值结构体，避免与别包键相撞）。
type tempKeyCtxKey struct{}

// tempKeyFrom 取当前请求命中的临时 SK；管理员密钥（或未启用鉴权）返回 false。
//
// 为什么要放进 context：chatCompletions 深处（选号之后）才需要知道「这次请求是
// 哪个临时 key 打来的」，为它给 8 个函数加参数既吵闹又容易漏；context 是这一层
// 天然的作用域，且 Anthropic/Responses 桥接用的 r.Clone 会原样带走它。
func tempKeyFrom(r *http.Request) (apikeys.Key, bool) {
	if r == nil {
		return apikeys.Key{}, false
	}
	k, ok := r.Context().Value(tempKeyCtxKey{}).(apikeys.Key)
	return k, ok
}

// plainKeyFrom 抽出请求携带的明文密钥：优先 `Authorization: Bearer`，
// 其次 Anthropic 原生 SDK 的 `x-api-key`。两者都没有返回空串。
//
// 与 httpauth 的分工：httpauth 负责「与已知密钥做常量时间比较」（管理员密钥走
// 那条路），本函数负责「把候选明文取出来交给摘要查表」（临时 SK 走这条）。
// 临时 SK 校验本身是「明文 → SHA-256 → 查 map」，不需要常量时间比较：摘要定长
// 且不可逆，长度/前缀差异不会泄露任何明文信息。
func plainKeyFrom(r *http.Request) string {
	if authz := r.Header.Get("Authorization"); strings.HasPrefix(authz, "Bearer ") {
		if tok := strings.TrimSpace(authz[len("Bearer "):]); tok != "" {
			return tok
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// authResult 鉴权结论。
type authResult struct {
	// tempKey 命中的临时 SK；管理员密钥/未启用鉴权时为零值。
	tempKey apikeys.Key
	// isTemp 报告是否由临时 SK 放行（管理员密钥与「未启用鉴权」都是 false）。
	isTemp bool
	// err 非 nil 表示拒绝；值为 apikeys.ErrUnknown / ErrExpired / ErrRevoked，
	// 或余额用尽时的 apikeys.ErrExhausted（状态码 402，不是 401——密钥本身有效，
	// 缺的是额度；混成 401 会让客户端以为密钥过期而去重签，问题反而更糟）。
	err error
}

// authenticate 校验请求身份，返回带上下文的新请求。
//
// 判定顺序：
//  1. 管理员密钥（apiKey 为空 = 未启用鉴权 → 直接放行，保持旧语义）；
//  2. 临时 SK 表（Store 为 nil 时跳过，测试与裸用场景不配置它）。
//
// 三条失败原因要分开：过期与撤销的文案不同——「已到期」提示对方找管理员续期，
// 「已撤销」提示对方密钥被收回。混成一句 invalid api key，使用者只会反复重试。
func (h *Handler) authenticate(r *http.Request) (*http.Request, authResult) {
	apiKey := h.loadLive().APIKey
	if apiKey == "" {
		return r, authResult{}
	}
	// 管理员密钥：两种头都认（面板/OpenAI 客户端发 Bearer，Anthropic SDK 发 x-api-key）。
	if httpauth.VerifyBearerOrAPIKey(r, apiKey) {
		return r, authResult{}
	}
	if h.cfg.TempKeys == nil {
		return r, authResult{err: apikeys.ErrUnknown}
	}
	key, err := h.cfg.TempKeys.Lookup(plainKeyFrom(r))
	if err != nil {
		return r, authResult{err: err}
	}
	// 余额闸门：密钥有效但额度用尽 → 拒绝。
	//
	// 放在鉴权层（而不是 chatCompletions 里）的唯一理由：/v1/chat/completions、
	// /v1/messages、/v1/responses 三条协议共用这一个出口，一处判定即全覆盖；
	// 写进 chatCompletions 也行，但那样每加一条新端点都得记得复制一次。
	//
	// 副作用是 /v1/models 与 /status 在余额用尽时也一起拒绝——这是有意的：
	// 一把「已停用」的密钥不该还能拿模型清单（否则使用者会以为只是某个模型不可用，
	// 继续换模型重试）。上下文里照旧挂着密钥元数据，方便上层记录「是谁」。
	ctx := context.WithValue(r.Context(), tempKeyCtxKey{}, key)
	if key.Exhausted() {
		return r.WithContext(ctx), authResult{tempKey: key, isTemp: true, err: apikeys.ErrExhausted}
	}
	return r.WithContext(ctx), authResult{tempKey: key, isTemp: true}
}

// authErrorMessage 把鉴权失败原因翻译成给使用者看的一句话（不含内部细节）。
func authErrorMessage(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, apikeys.ErrExpired):
		return "this API key has expired, please ask the administrator to extend or issue a new one"
	case errors.Is(err, apikeys.ErrRevoked):
		return "this API key has been revoked by the administrator"
	case errors.Is(err, apikeys.ErrExhausted):
		return "this API key has run out of balance, please ask the administrator to top up"
	default:
		return "missing or invalid API key"
	}
}

// authStatus 把鉴权失败原因映射成 HTTP 状态码。
//
// 只有「余额用尽」是 402 Payment Required（OpenAI 语义 = insufficient_quota），
// 其余一律 401。分开的理由：402 是可充值解决的额度问题，401 是身份问题；客户端
// 与使用者看到的下一步动作完全不同（找管理员充值 vs 检查密钥是否贴错）。
func authStatus(err error) int {
	if errors.Is(err, apikeys.ErrExhausted) {
		return http.StatusPaymentRequired
	}
	return http.StatusUnauthorized
}

// authErrorCode 给 OpenAI 错误信封挑一个 code（402 用 insufficient_quota，
// 便于客户端按 code 分支处理；其余保持历史值 invalid_api_key，零回归）。
func authErrorCode(err error) string {
	if errors.Is(err, apikeys.ErrExhausted) {
		return "insufficient_quota"
	}
	return "invalid_api_key"
}

// modelAllowed 判定当前请求能不能用 realm + bareModel 这个模型。
//
// 仅对临时 SK 生效：管理员密钥不限模型（否则管理员自己也调不动新模型）。
// 白名单语义见 apikeys.Key.AllowsModel（空表 = 不限制）。
func modelAllowed(r *http.Request, realm, bareModel string) bool {
	k, ok := tempKeyFrom(r)
	if !ok {
		return true
	}
	return k.AllowsModel(realm, bareModel)
}

// touchTempKey 累加临时 SK 的使用统计与计费（按模型拆分，见 apikeys.Record）。
//
// 只改内存，落盘交给 apikeys.Store 的后台 flusher（请求路径上不做磁盘 IO）。
// 金额在这一步按「本次命中的规则」算好后累加：单价日后被改，历史账不跟着变。
// 没有配 PriceRules 的密钥走同一条路径，只是 BilledCredit 恒为 0——即「只统计、
// 不计费」，符合「规则可写可不写」的需求。
func (h *Handler) touchTempKey(r *http.Request, d tempKeyDelta) {
	if h.cfg.TempKeys == nil {
		return
	}
	if k, ok := tempKeyFrom(r); ok {
		d.KeyID = k.ID
		h.cfg.TempKeys.Record(k.ID, apikeys.Delta{
			Realm:             d.Realm,
			Model:             d.Model,
			PromptTokens:      d.PromptTokens,
			CompletionTokens:  d.CompletionTokens,
			TotalTokens:       d.TotalTokens,
			CacheHitTokens:    d.CacheHitTokens,
			CacheMissTokens:   d.CacheMissTokens,
			HasCache:          d.HasCache,
			UpstreamCredit:    d.UpstreamCredit,
			HasUpstreamCredit: d.HasUpstreamCredit,
			IP:                d.IP,
		})
	}
}

// tempKeyDelta 是「一次成功请求」要记到临时 SK 账上的全部信息。
// 单独定义而不是直接复用 pool/usage 的 delta：那两者各带本包之外的字段语义，
// 直接复用会让临时 SK 的账目口径随它们漂移（比如 usage 加了个字段就没人知道
// 该不该计费）。
type tempKeyDelta struct {
	KeyID             string
	Realm             string
	Model             string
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
