// Package apikeys 面板签发的「临时 SK」存储与校验。
//
// 诉求：管理员要把网关临时借给别人（同事/朋友/外包），但不想让对方进管理面板，
// 又希望能定时到期、随时收回、并限制能用哪些模型。于是把「密钥」从单一全局
// api_key（config.json，明文，能进面板）里拆出一层：
//
//   - 全局 api_key 仍是「管理员密钥」：能进面板、能调全部模型；
//   - 临时 SK 只能在 /v1/* 上使用：不能进面板、可设到期、可限模型。
//
// 安全设计：
//   - 只存 SHA-256 摘要：文件泄露也拿不到明文（摘要不可逆），校验走「明文→摘要→
//     查表」，不需要在任何时候回读明文；
//   - 明文只在创建响应里返回一次，界面明确提示「只显示一次」；
//   - 前缀（sk-abcd1234…）单独留一份，供面板列表展示与人工核对，长度不足以爆破；
//   - 过期/撤销后立即失效（Lookup 每次实时判定，不做缓存）；
//   - 落盘用 tmp + rename 原子替换，权限 0600。
//
// 并发：读多写少，RWMutex 保护三个 map；计数（Touch）只改内存并置脏，
// 由后台 flusher 每 30s 落一次盘，避免每个请求都写文件。
package apikeys

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 预定义的判定原因（Lookup 返回，调用方据此给不同错误文案）。
var (
	// ErrUnknown 密钥不存在（含从不存在的随机串）。
	ErrUnknown = errors.New("unknown api key")
	// ErrExpired 密钥已到期。
	ErrExpired = errors.New("api key expired")
	// ErrRevoked 密钥已被管理员撤销。
	ErrRevoked = errors.New("api key revoked")
	// ErrExhausted 密钥的余额已耗尽（配额用尽，需管理员调高上限）。
	ErrExhausted = errors.New("api key balance exhausted")
)

// Key 一把临时 SK 的元数据（不含明文，明文只在创建时返回一次）。
type Key struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Prefix string `json:"prefix"` // "sk-abcd1234"，仅展示用
	Hash   string `json:"hash"`   // sha256(明文) 的十六进制
	Note   string `json:"note,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt 零值 = 永不过期。
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// RevokedAt 非零 = 已撤销（撤销后无论到期与否都不再放行）。
	RevokedAt time.Time `json:"revoked_at,omitempty"`

	// Models 模型白名单：空 = 不限制。
	// 条目可为 "cn:deepseek-v4"（带 realm）、"deepseek-v4"（任意 realm）、
	// 或通配前缀 "cn:claude*" / "deepseek*"。
	Models []string `json:"models,omitempty"`

	// PriceRules 计费规则（可选）：空 = 不计费，只统计请求数与 Token。
	// 每条规则按模型匹配（语义与 Models 白名单一致），金额单位由管理员自定。
	// 改规则不影响已累计的历史金额（金额在每次请求写入时算好，见 billing.go）。
	PriceRules []PriceRule `json:"price_rules,omitempty"`

	// CreditLimit 余额上限（配额）：>0 时，累计消费 BilledCredit 达到该值后
	// 本密钥拒绝调用；0 = 不限额（默认，老数据零回归）。
	//
	// 与 BilledCredit 的关系只有一条：剩余 = CreditLimit - BilledCredit。
	// 因此「充值」在面板上表现为把这个上限调高（已消费额不动），而不是往账上
	// 再记一笔——一套算术，不会出现「余额」与「已消费」互相矛盾的两组数字。
	CreditLimit float64 `json:"credit_limit,omitempty"`

	// 使用统计（面板展示 + 计费累计）。
	LastUsedAt       time.Time `json:"last_used_at,omitempty"`
	LastIP           string    `json:"last_ip,omitempty"`
	Requests         int64     `json:"requests"`
	TotalTokens      int64     `json:"total_tokens"`
	PromptTokens     int64     `json:"prompt_tokens,omitempty"`
	CompletionTokens int64     `json:"completion_tokens,omitempty"`
	CacheHitTokens   int64     `json:"cache_hit_tokens,omitempty"`
	CacheMissTokens  int64     `json:"cache_miss_tokens,omitempty"`
	// BilledCredit 按本密钥 PriceRules 算出的应计金额合计（无规则时恒为 0）。
	BilledCredit float64 `json:"billed_credit,omitempty"`
	// UpstreamCredit 上游 usage.credit 实际扣除的额度合计（与 BilledCredit 是两个口径）。
	UpstreamCredit        float64 `json:"upstream_credit,omitempty"`
	UpstreamCreditSamples int64   `json:"upstream_credit_samples,omitempty"`
	// Usage 按模型拆分的用量明细（面板「用量明细」抽屉用）。
	Usage []ModelUsage `json:"usage,omitempty"`
}

// Status 返回展示用状态：active / expired / revoked。
func (k Key) Status(now time.Time) string {
	if !k.RevokedAt.IsZero() {
		return "revoked"
	}
	if !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt) {
		return "expired"
	}
	return "active"
}

// Active 报告该密钥在 now 时刻是否可用。
func (k Key) Active(now time.Time) bool { return k.Status(now) == "active" }

// AllowsModel 判定该密钥能否使用 realm + bareModel 对应的模型。
//
// 白名单为空 = 不限制（默认语义：临时给某人用，但不加额外束缚）。
// 否则按条目逐个匹配，命中即放行：
//  1. "realm:bare" 完全相等（realm 可为 cn/global）；
//  2. bare 完全相等（不限 realm）；
//  3. 末尾带 "*" 的前缀匹配（"cn:claude*" 匹配 cn:claude-3-5-sonnet，等等）。
//
// bareModel 已在调用侧剥掉 realm 前缀，此处只做纯字符串比对，不做归一化，
// 避免「看着白名单里有、实际匹配不上」的静默失败。
func (k Key) AllowsModel(realm, bareModel string) bool {
	if len(k.Models) == 0 {
		return true
	}
	for _, raw := range k.Models {
		if modelPatternMatch(raw, realm, bareModel) {
			return true
		}
	}
	return false
}

// fileFormat 落盘格式（带 version 便于将来迁移）。
type fileFormat struct {
	Version int   `json:"version"`
	Keys    []Key `json:"keys"`
}

const fileVersion = 1

// Store 临时 SK 仓库。path 为空 = 纯内存（测试/未配置落盘时使用）。
type Store struct {
	mu     sync.RWMutex
	path   string
	byID   map[string]*Key
	byHash map[string]string // sha256hex → id

	dirty atomic.Bool

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup

	// now 可注入（测试用）；nil 时用 time.Now。
	now func() time.Time
}

// New 构造仓库：path 存在则加载（文件不存在 = 空仓库，不报错）。
// path 的父目录会自动创建（首次创建密钥时）。
func New(path string) (*Store, error) {
	s := &Store{
		path:   path,
		byID:   map[string]*Key{},
		byHash: map[string]string{},
		stopCh: make(chan struct{}),
	}
	if path != "" {
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Store) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // 首次运行：空仓库
		}
		return fmt.Errorf("read apikeys: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		// 损坏不静默吞：宁可启动失败，也不要悄悄把所有临时 key 归零
		// （对方会突然 401，而管理员在面板上看到的是一个空列表，不知为何）。
		return fmt.Errorf("parse apikeys %s: %w", s.path, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range f.Keys {
		k := f.Keys[i]
		if k.ID == "" || k.Hash == "" {
			continue
		}
		cp := k
		s.byID[cp.ID] = &cp
		s.byHash[cp.Hash] = cp.ID
	}
	return nil
}

// saveLocked 原子落盘（调用方须持有写锁或确保独占）。
func (s *Store) saveLocked() error {
	if s.path == "" {
		s.dirty.Store(false)
		return nil
	}
	keys := make([]Key, 0, len(s.byID))
	for _, k := range s.byID {
		keys = append(keys, *k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if !keys[i].CreatedAt.Equal(keys[j].CreatedAt) {
			return keys[i].CreatedAt.After(keys[j].CreatedAt)
		}
		return keys[i].ID < keys[j].ID
	})
	raw, err := json.MarshalIndent(fileFormat{Version: fileVersion, Keys: keys}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal apikeys: %w", err)
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir apikeys dir: %w", err)
		}
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write apikeys: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace apikeys: %w", err)
	}
	s.dirty.Store(false)
	return nil
}

// Flush 立即落盘（已脏才写）。供停机与面板强制保存调用。
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty.Load() {
		return nil
	}
	return s.saveLocked()
}

// Start 启动后台落盘循环（计数变更 30s 一把）；重复调用无副作用。
func (s *Store) Start() {
	if s.path == "" {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.stopCh:
				return
			case <-t.C:
				_ = s.Flush()
			}
		}
	}()
}

// Stop 停止后台循环并做最后一次落盘。
func (s *Store) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.wg.Wait()
	_ = s.Flush()
}

// Spec 是签发一把密钥所需的全部参数。
//
// 用具名结构而不是继续往 Create 上加位置参数：字段一多，调用处就是一串裸值，
// 谁在第 5 个位置传了什么得回头数一遍，加字段时每个调用点都要改一遍。
type Spec struct {
	Name        string
	TTL         time.Duration // <= 0 = 永不过期
	Models      []string      // nil/空 = 不限制模型
	Note        string
	PriceRules  []PriceRule // 空 = 不计费（只统计用量）
	CreditLimit float64     // <= 0 = 不限额
}

// Create 签一把新 SK，返回元数据与**明文**（明文只此一次，不落盘）。
// ttl <= 0 表示永不过期；models 为 nil/空表示不限制模型；不带计费规则。
func (s *Store) Create(name string, ttl time.Duration, models []string, note string) (Key, string, error) {
	return s.CreateWith(Spec{Name: name, TTL: ttl, Models: models, Note: note})
}

// CreateWithRules 同 Create，另外带上计费规则（rules 为空 = 不计费）。
func (s *Store) CreateWithRules(name string, ttl time.Duration, models []string, note string, rules []PriceRule) (Key, string, error) {
	return s.CreateWith(Spec{Name: name, TTL: ttl, Models: models, Note: note, PriceRules: rules})
}

// CreateWith 按 Spec 签发。白名单 / 规则 / 余额上限与密钥**同一次落盘写入**，
// 避免「先签发成功、再设规则失败」留下半截状态。
func (s *Store) CreateWith(spec Spec) (Key, string, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = "临时密钥"
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return Key{}, "", fmt.Errorf("gen api key: %w", err)
	}
	plain := "sk-" + base64.RawURLEncoding.EncodeToString(buf)
	now := s.clock()
	k := Key{
		ID:         "k_" + randomHex(6),
		Name:       name,
		Prefix:     prefixOf(plain),
		Hash:       Hash(plain),
		Note:       strings.TrimSpace(spec.Note),
		CreatedAt:  now,
		Models:     normalizeModels(spec.Models),
		PriceRules: NormalizePriceRules(spec.PriceRules),
		// 余额上限：<=0 / NaN 一律归 0（= 不限额）；负数在配额上没有合法含义。
		CreditLimit: normalizeCreditLimit(spec.CreditLimit),
	}
	if spec.TTL > 0 {
		k.ExpiresAt = now.Add(spec.TTL)
	}

	s.mu.Lock()
	s.byID[k.ID] = &k
	s.byHash[k.Hash] = k.ID
	s.dirty.Store(true)
	err := s.saveLocked()
	if err != nil {
		// 落盘失败必须回滚内存表：否则这把密钥留在列表里、却因为返回了空明文
		// 而永远拿不到明文（管理员会看到一把谁也用不了的「幽灵密钥」），
		// 重启后它又消失（文件里没有），状态凭空漂移。
		delete(s.byID, k.ID)
		delete(s.byHash, k.Hash)
	}
	s.mu.Unlock()
	if err != nil {
		return Key{}, "", err
	}
	return k, plain, nil
}

// List 返回全部密钥（创建时间倒序）。
func (s *Store) List() []Key {
	s.mu.RLock()
	out := make([]Key, 0, len(s.byID))
	for _, k := range s.byID {
		out = append(out, *k)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get 按 ID 取一份拷贝。
func (s *Store) Get(id string) (Key, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k, ok := s.byID[id]
	if !ok {
		return Key{}, false
	}
	return *k, true
}

// Lookup 用明文校验并返回对应密钥。失败时返回带原因的 error：
// ErrUnknown / ErrExpired / ErrRevoked（调用方据此给 401 文案）。
//
// 比较方式：明文先做 SHA-256，再按摘要查表。摘要等长（32 字节）且不可逆，
// 因此不存在「按长度/前缀时序猜明文」的利用面；也不需要逐条 ConstantTimeCompare。
func (s *Store) Lookup(plain string) (Key, error) {
	plain = strings.TrimSpace(plain)
	if plain == "" {
		return Key{}, ErrUnknown
	}
	h := Hash(plain)
	s.mu.RLock()
	id, ok := s.byHash[h]
	var k *Key
	if ok {
		k = s.byID[id]
	}
	if k == nil {
		s.mu.RUnlock()
		return Key{}, ErrUnknown
	}
	cp := *k
	s.mu.RUnlock()

	now := s.clock()
	switch cp.Status(now) {
	case "revoked":
		return cp, ErrRevoked
	case "expired":
		return cp, ErrExpired
	}
	return cp, nil
}

// Revoke 撤销一把密钥（保留记录，可审计）。
func (s *Store) Revoke(id string) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		if !k.RevokedAt.IsZero() {
			return false
		}
		k.RevokedAt = now
		return true
	})
}

// Restore 解除撤销（事后反悔时用；已过期的仍然过期）。
func (s *Store) Restore(id string) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		if k.RevokedAt.IsZero() {
			return false
		}
		k.RevokedAt = time.Time{}
		return true
	})
}

// ExpireNow 让密钥立即到期（等价于「手动到期」这一诉求）。
func (s *Store) ExpireNow(id string) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		// 已是过期态就不动，避免把「到期时间」改写成 now 而丢失原始到期信息。
		if !k.ExpiresAt.IsZero() && !now.Before(k.ExpiresAt) {
			return false
		}
		k.ExpiresAt = now
		return true
	})
}

// SetExpiry 设置到期时间（zero = 永不过期），面板「延长 / 改期」用。
func (s *Store) SetExpiry(id string, at time.Time) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		k.ExpiresAt = at
		return true
	})
}

// SetModels 覆盖模型白名单（nil/空 = 不限制）。
func (s *Store) SetModels(id string, models []string) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		k.Models = normalizeModels(models)
		return true
	})
}

// SetMeta 改展示信息（名字 / 备注）。空串字段表示「不改」（不去覆盖既有值），
// 避免前端只改备注时把名字清空。
func (s *Store) SetMeta(id, name, note string) error {
	return s.mutate(id, func(k *Key, now time.Time) bool {
		changed := false
		if v := strings.TrimSpace(name); v != "" && v != k.Name {
			k.Name = v
			changed = true
		}
		if v := strings.TrimSpace(note); v != "" && v != k.Note {
			k.Note = v
			changed = true
		}
		return changed
	})
}

// Delete 彻底移除（撤销 vs 删除：撤销留痕，删除不留）。
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.byID[id]
	if !ok {
		return ErrUnknown
	}
	delete(s.byHash, k.Hash)
	delete(s.byID, id)
	s.dirty.Store(true)
	return s.saveLocked()
}

// mutate 通用「找到 + 改 + 落盘」；fn 返回 false 表示无变化（跳过落盘）。
func (s *Store) mutate(id string, fn func(k *Key, now time.Time) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.byID[id]
	if !ok {
		return ErrUnknown
	}
	if !fn(k, s.clock()) {
		return nil
	}
	s.dirty.Store(true)
	return s.saveLocked()
}

// Touch 只累加「请求数 + Token 合计」（不含模型维度、不计费）。
//
// 保留它是为了兼容既有调用方与测试；网关主链路已改走 Record（带模型维度与
// 计费）。内部直接委托 Record，保证「怎么算一次请求」只有一处实现——
// 两条独立的累加路径迟早会算出不一致的请求数。
func (s *Store) Touch(id string, tokens int64, ip string) {
	s.Record(id, Delta{Model: "(unknown)", TotalTokens: tokens, IP: ip})
}

// Hash 返回明文密钥的 SHA-256 十六进制摘要（存储与校验的唯一凭据）。
func Hash(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// prefixOf 取展示前缀：保留 "sk-" + 8 位，长度不足以复原明文。
func prefixOf(plain string) string {
	const keep = 8
	s := strings.TrimPrefix(plain, "sk-")
	if len(s) <= keep {
		return "sk-" + s
	}
	return "sk-" + s[:keep]
}

// randomHex 生成 n 字节随机数的十六进制串（ID 用，无需密码学强度之外的处理）。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// 极端情况（熵池不可用）：退回时间戳派生，保证 ID 唯一性优先于随机性。
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// normalizeModels 清洗白名单：去空白、去重、保序。
func normalizeModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(models))
	out := make([]string, 0, len(models))
	for _, m := range models {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
