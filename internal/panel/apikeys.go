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
		"id":           v.ID,
		"name":         v.Name,
		"prefix":       v.Prefix,
		"note":         v.Note,
		"created_at":   v.CreatedAt,
		"models":       v.Models,
		"requests":     v.Requests,
		"total_tokens": v.TotalTokens,
		"status":       v.Status,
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
	return json.Marshal(m)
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
		out = append(out, apiKeyView{Key: k, Status: k.Status(now)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

// apiKeyCreate 签发一把新密钥。请求体：
//
//	{"name":"张三","ttl_hours":24,"models":["cn:deepseek*"],"note":"外包"}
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
		Name      string   `json:"name"`
		TTLHours  float64  `json:"ttl_hours"`
		ExpiresAt string   `json:"expires_at"`
		Models    []string `json:"models"`
		Note      string   `json:"note"`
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
	key, plain, err := p.cfg.TempKeys.Create(req.Name, ttl, req.Models, req.Note)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "create api key: "+err.Error())
		return
	}
	// 白名单以「规范化后的结果」为准回填：前端拿到什么就展示什么，
	// 不会出现「输入了 3 条、实际存了 2 条（去重）」的错位。
	log.Printf("panel: 签发临时 SK id=%s name=%q models=%v expires=%s",
		key.ID, key.Name, key.Models, fmtExpiry(key.ExpiresAt))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"key":    plain,
		"record": apiKeyView{Key: key, Status: key.Status(time.Now())},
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
		Name      string    `json:"name"`
		Note      string    `json:"note"`
		Models    *[]string `json:"models"`
		ExpiresAt *string   `json:"expires_at"`
		TTLHours  float64   `json:"ttl_hours"`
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
	if strings.TrimSpace(req.Name) != "" || strings.TrimSpace(req.Note) != "" {
		if err := p.cfg.TempKeys.SetMeta(id, req.Name, req.Note); err != nil {
			writeKeyErr(w, err)
			return
		}
	}
	key, _ := p.cfg.TempKeys.Get(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"record": apiKeyView{Key: key, Status: key.Status(time.Now())},
	})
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

// fmtExpiry 日志用的到期时间格式（零值 = 永不过期）。
func fmtExpiry(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Format(time.RFC3339)
}
