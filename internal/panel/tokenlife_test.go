// tokenLifeChip：access token 剩余寿命 / renew_dead 预警的前端渲染回归测试。
package panel

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAppJSTokenLifeChip(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; token life chip test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8').replace(/\r\n/g, '\n');
const grab = name => {
  const start = src.indexOf('function ' + name + '(');
  if (start < 0) throw new Error(name + ' not found');
  const end = src.indexOf('\n}\n', start);
  return src.slice(start, end + 3);
};
const ctx = { Number, String, Math, RegExp };
vm.createContext(ctx);
vm.runInContext(grab('esc') + grab('dur') + grab('tokenLifeChip') + '\nthis.tokenLifeChip=tokenLifeChip;', ctx);
const pick = s => ctx.tokenLifeChip(s);
process.stdout.write(JSON.stringify({
  renewDead: pick({ token_state: 'renew_dead', renew_dead_reason: 'session_dead', token_remaining_sec: 3000 }),
  renewDeadNoReason: pick({ token_state: 'renew_dead' }),
  expiring: pick({ token_state: 'expiring', token_remaining_sec: 120 }),
  ok: pick({ token_state: 'ok', token_remaining_sec: 3600 }),
  expired: pick({ token_state: 'expiring', token_remaining_sec: 0 }),
  unknown: pick({ token_state: 'unknown' }),
  nil: pick(null),
  escaped: pick({ token_state: 'renew_dead', renew_dead_reason: '<img src=x onerror=alert(1)>' }),
}));`
	f, err := os.CreateTemp(t.TempDir(), "token-life-*.cjs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(script); err != nil {
		t.Fatal(err)
	}
	f.Close()
	out, err := exec.Command(node, f.Name(), "app.js").CombinedOutput()
	if err != nil {
		t.Fatalf("token life chip node test failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	for _, want := range []string{
		`"renewDead":"<div`,
		"需重登",
		"token 剩余 1时00分",
		"token 剩余 2分",
		"token 已过期",
		`"unknown":""`,
		`"nil":""`,
		`color:var(--bad)`,
		`color:var(--warn)`,
		`color:var(--ink-3)`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q 于输出:\n%s", want, got)
		}
	}
	// renew_dead_reason 必须转义（不得直接注入 HTML）。
	if strings.Contains(got, `<img src=x`) {
		t.Errorf("renew_dead_reason 未转义（XSS）:\n%s", got)
	}
	if !strings.Contains(got, `&lt;img src=x`) {
		t.Errorf("renew_dead_reason 应转义为 &lt;:\n%s", got)
	}
}
