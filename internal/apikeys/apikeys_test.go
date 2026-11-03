package apikeys

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "apikeys.json")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, path
}

// 创建 → 校验 → 明文只返回一次（List 里不含明文）。
func TestCreateAndLookup(t *testing.T) {
	s, path := newTestStore(t)
	k, plain, err := s.Create("小王", time.Hour, []string{"cn:deepseek-v4"}, "备注")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(plain, "sk-") {
		t.Fatalf("plain key should start with sk-, got %q", plain)
	}
	if k.Prefix == plain {
		t.Fatal("prefix must not equal the plaintext key")
	}
	if !strings.HasPrefix(plain, strings.TrimSuffix(k.Prefix, "")[:len(k.Prefix)]) {
		t.Fatalf("prefix %q is not a prefix of plaintext", k.Prefix)
	}
	if got := k.Status(time.Now()); got != "active" {
		t.Fatalf("status = %q, want active", got)
	}

	// 文件里不能出现明文。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if strings.Contains(string(raw), plain) {
		t.Fatal("plaintext key must never be persisted")
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse file: %v", err)
	}
	if len(f.Keys) != 1 || f.Keys[0].Hash != Hash(plain) {
		t.Fatalf("file should hold one key with sha256 hash, got %+v", f)
	}

	got, err := s.Lookup(plain)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got.ID != k.ID || got.Name != "小王" {
		t.Fatalf("lookup mismatch: %+v", got)
	}

	if _, err := s.Lookup("sk-not-a-real-key"); err != ErrUnknown {
		t.Fatalf("unknown key: err = %v, want ErrUnknown", err)
	}
	if _, err := s.Lookup(""); err != ErrUnknown {
		t.Fatalf("empty key: err = %v, want ErrUnknown", err)
	}
}

// 到期后立即失效，且不依赖后台循环。
func TestExpiry(t *testing.T) {
	s, _ := newTestStore(t)
	now := time.Now()
	s.now = func() time.Time { return now }

	k, plain, err := s.Create("短期", 10*time.Minute, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := s.Lookup(plain); err != nil {
		t.Fatalf("before expiry: %v", err)
	}

	now = now.Add(11 * time.Minute)
	if _, err := s.Lookup(plain); err != ErrExpired {
		t.Fatalf("after expiry: err = %v, want ErrExpired", err)
	}
	if got := k.Status(now); got != "expired" {
		t.Fatalf("status = %q, want expired", got)
	}

	// 永不过期的密钥不受时间影响。
	_, forever, err := s.Create("长期", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	now = now.Add(10000 * time.Hour)
	if _, err := s.Lookup(forever); err != nil {
		t.Fatalf("forever key should stay valid: %v", err)
	}
}

// 撤销 / 解除撤销 / 手动到期 / 删除。
func TestRevokeExpireDelete(t *testing.T) {
	s, _ := newTestStore(t)
	k, plain, err := s.Create("x", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Revoke(k.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, err := s.Lookup(plain); err != ErrRevoked {
		t.Fatalf("revoked: err = %v, want ErrRevoked", err)
	}
	if err := s.Restore(k.ID); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if _, err := s.Lookup(plain); err != nil {
		t.Fatalf("after restore: %v", err)
	}

	if err := s.ExpireNow(k.ID); err != nil {
		t.Fatalf("ExpireNow: %v", err)
	}
	if _, err := s.Lookup(plain); err != ErrExpired {
		t.Fatalf("expired now: err = %v, want ErrExpired", err)
	}

	k2, _, err := s.Create("y", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Delete(k2.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := s.Get(k2.ID); ok {
		t.Fatal("deleted key should be gone")
	}
	if err := s.Delete("k_missing"); err != ErrUnknown {
		t.Fatalf("delete missing: err = %v, want ErrUnknown", err)
	}
}

// 模型白名单匹配：精确 / 裸名跨域 / 通配 / 空表放行。
func TestAllowsModel(t *testing.T) {
	cases := []struct {
		name   string
		models []string
		realm  string
		bare   string
		want   bool
	}{
		{"empty allows all", nil, "cn", "deepseek-v4", true},
		{"exact with realm", []string{"cn:deepseek-v4"}, "cn", "deepseek-v4", true},
		{"realm mismatch", []string{"cn:deepseek-v4"}, "global", "deepseek-v4", false},
		{"bare matches any realm", []string{"deepseek-v4"}, "global", "deepseek-v4", true},
		{"not listed", []string{"deepseek-v4"}, "cn", "kimi-k3", false},
		{"prefix wildcard", []string{"cn:claude*"}, "cn", "claude-3-5-sonnet", true},
		{"prefix wildcard other realm", []string{"cn:claude*"}, "global", "claude-3-5-sonnet", false},
		{"bare wildcard", []string{"deepseek*"}, "global", "deepseek-v4-flash", true},
		{"blank entries ignored", []string{"  ", "cn:deepseek-v4"}, "cn", "deepseek-v4", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := Key{Models: normalizeModels(c.models)}
			if got := k.AllowsModel(c.realm, c.bare); got != c.want {
				t.Fatalf("AllowsModel(%q,%q) = %v, want %v", c.realm, c.bare, got, c.want)
			}
		})
	}
}

// 落盘 → 重新加载，元数据与校验能力都保留。
func TestPersistReload(t *testing.T) {
	s, path := newTestStore(t)
	k, plain, err := s.Create("持久", 48*time.Hour, []string{"cn:a", "global:b"}, "n")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	s2, err := New(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, err := s2.Lookup(plain)
	if err != nil {
		t.Fatalf("lookup after reload: %v", err)
	}
	if got.ID != k.ID || got.Name != "持久" || len(got.Models) != 2 {
		t.Fatalf("reload mismatch: %+v", got)
	}
	if got.ExpiresAt.IsZero() {
		t.Fatal("expiry should survive reload")
	}
}

// 计数落盘：Touch 只置脏，Flush 后持久化。
func TestTouchAndFlush(t *testing.T) {
	s, path := newTestStore(t)
	k, _, err := s.Create("count", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	s.Touch(k.ID, 120, "1.2.3.4")
	s.Touch(k.ID, 80, "")
	got, _ := s.Get(k.ID)
	if got.Requests != 2 || got.TotalTokens != 200 || got.LastIP != "1.2.3.4" {
		t.Fatalf("touch stats wrong: %+v", got)
	}
	if err := s.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	s2, err := New(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got2, _ := s2.Get(k.ID)
	if got2.Requests != 2 || got2.TotalTokens != 200 {
		t.Fatalf("stats not persisted: %+v", got2)
	}
	// 未知 id 的 Touch 必须静默（并发收尾时不 panic）。
	s.Touch("k_nope", 1, "")
}

// 并发读写不得触发 data race / panic（-race 下跑）。
func TestConcurrentUse(t *testing.T) {
	s, _ := newTestStore(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	plain := ""
	first, plainKey, err := s.Create("conc", 0, nil, "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	plain = plainKey
	_ = first

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				// 另一路正在 Revoke→Restore 的窗口里，Lookup 返回 ErrRevoked 是
				// 正确语义（撤销即刻生效），不是并发缺陷；只要没有 panic/race 即可。
				if _, err := s.Lookup(plain); err != nil && err != ErrRevoked {
					t.Errorf("lookup: %v", err)
					return
				}
				s.Touch(first.ID, 1, "127.0.0.1")
				_ = s.List()
				if i == 0 && j == 0 {
					mu.Lock()
					_ = s.Revoke(first.ID)
					_ = s.Restore(first.ID)
					mu.Unlock()
				}
			}
		}(i)
	}
	wg.Wait()
}

// 损坏文件必须报错，而不是静默清空（否则对方会莫名 401）。
func TestCorruptFileFailsFast(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "apikeys.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(path); err == nil {
		t.Fatal("expected error for corrupt apikeys file")
	}
}

// 落盘失败必须回滚内存表：否则返回空明文、密钥却留在列表里（幽灵密钥），
// 重启后又消失——管理员无法分辨「签发成功但没记下明文」到底发生了没有。
func TestCreateRollsBackOnSaveFailure(t *testing.T) {
	dir := t.TempDir()
	// 把父目录占位成一个普通文件 → MkdirAll 必然失败，saveLocked 返回错误。
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New("") // 空 path 不落盘，先建仓库再指向坏路径
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.path = filepath.Join(blocker, "apikeys.json")

	if _, _, err := s.Create("失败", 0, nil, ""); err == nil {
		t.Fatal("Create should fail when the file cannot be written")
	}
	if got := len(s.List()); got != 0 {
		t.Fatalf("failed Create must not leave a record behind, got %d", got)
	}
}

// 空文件（首次创建前的占位）视为空仓库。
func TestEmptyFileTreatedAsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "apikeys.json")
	if err := os.WriteFile(path, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if len(s.List()) != 0 {
		t.Fatal("empty file should yield empty store")
	}
}
