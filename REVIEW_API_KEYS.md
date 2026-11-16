# Review：面板「密钥」页 —— 临时 SK（用户级密钥）签发与管理

本次改动给管理面板加了一个**密钥**视图，用于签发**临时 SK**：把网关借给别人用，
但对方进不了后台、能随时收回、能限死可用模型。

既有行为（管理员 `api_key`、`/v1/*` 三种协议、面板其余视图）**零改动**：
未注入临时 SK 仓库时（`TempKeys == nil`）网关与面板的行为与改动前逐位一致。

版本：`1.14.0-panel`（`cmd/server/main.go` 的 `appVersion`）。

---

## 1. 为什么做、做成什么样

改前只有**一把**密钥：`config.json` 的 `api_key`。它同时是「调用凭证」和「管理凭证」，
于是「把网关借给别人」只有两种做法，都不合适：

- 把管理员 `api_key` 给对方 —— 对方能进面板、能改配置、能看/移除所有账号、能看别人的用量；
- 每借一个人就新建一个网关进程 —— 一份账号池被拆成多份，成本与运维都翻倍。

所以把密钥拆成**两层**，职责不重叠：

| | 管理员密钥（`api_key`） | 临时 SK（本次新增） |
|---|---|---|
| 来源 | `config.json` / 面板配置页 | 面板「密钥」页签发，落盘 `data/apikeys.json` |
| 进 `/panel/` | ✅ | ❌ 401（面板只认管理员密钥） |
| 看 `/status` | ✅ | ❌ 403 `forbidden`（账号池是管理员视图） |
| 调 `/v1/chat/completions`、`/v1/responses`、`/v1/messages` | ✅ 不限模型 | ✅ 受**模型白名单**约束 |
| `/v1/models` | 全量目录 | 只列白名单内模型 |
| 到期 | 改 `api_key` 即全体失效 | 单把独立，可定时到期 / 立即到期 |
| 撤销 | —— | 撤销 / 恢复 / 删除，即时生效 |

**设计主线**：把「准入」收敛到一个函数（`authenticate`），把「管理动作」收敛到一个
store（`apikeys.Store`），两者共享同一个实例——于是面板上一点撤销，网关下一个请求
就 401，不需要通知、不需要 TTL、不需要重启。

---

## 2. 新增文件

### `internal/apikeys/apikeys.go`（483 行，新包）

临时 SK 的存储与校验，与 HTTP 无关（可单测、可复用）：

- **`Key`**：`ID` / `Name` / `Prefix`（展示用 `sk-abcd1234`）/ `Hash`（`sha256(明文)` 十六进制）/
  `Note` / `CreatedAt` / `ExpiresAt`（零值 = 永不过期）/ `RevokedAt` / `Models`（白名单）/
  `LastUsedAt` / `LastIP` / `Requests` / `TotalTokens`。
- **`Key.Status(now)`** → `active` / `expired` / `revoked`。**撤销优先于过期**：一把既被撤销
  又已过期的密钥报 `revoked`（管理员先动的手，文案该这么说）。
- **`Key.AllowsModel(realm, bare)`**：白名单匹配（语法见 §5）。
- **`Store`**：`New(path)` / `Create` / `List` / `Get` / `Lookup` / `Revoke` / `Restore` /
  `ExpireNow` / `SetExpiry` / `SetModels` / `SetMeta` / `Delete` / `Touch` / `Flush` /
  `Start` / `Stop`。
  - `path == ""` = 纯内存（测试与裸用场景，不产生文件）；
  - 文件不存在 = 空仓库（首次运行不报错）；文件**损坏 = 启动失败**（见 §4）；
  - `Start()` 每 30s 把脏数据落一次盘，`Stop()` 停循环并强制 `Flush()`；
  - `Create` 落盘失败会**回滚内存表**：先把记录写进内存、再 `saveLocked()`，失败时删掉
    这条记录并把错误返回给面板——否则会出现「列表里有这行、但明文是空的」幽灵密钥
    （管理员既拿不到密钥，也无法复现），重启后它又从文件里消失。
- **`Hash(plain)`**：`sha256` 十六进制。**落盘与面板响应都不含明文**。

为什么单独成包：`internal/server`（网关准入）与 `internal/panel`（管理动作）都要用它，
放进任一侧都会造成反向依赖；而且这层是纯数据逻辑，独立包才好做「并发 / 损坏 / 持久化」
这类不涉及 HTTP 的测试。

### `internal/apikeys/apikeys_test.go`（306 行）

10 个用例：创建与查询（含「文件里不含明文」断言）、到期、撤销/恢复/立即到期/删除、
白名单表驱动（含通配与跨域）、持久化重载、Touch + Flush、并发（多 goroutine 同时
`Lookup`/`Touch`/`Create`，`-race` 下无问题）、损坏文件 fail-fast、空文件视为空仓库、
落盘失败回滚 (`TestCreateRollsBackOnSaveFailure`：把父目录占成普通文件，让 `MkdirAll` 失败)。

### `internal/server/apiauth.go`（99 行）

网关侧的**统一准入层**：

- `authenticate(r) (*http.Request, authResult)`：判定顺序为
  1. `api_key` 为空 → 直接放行（保持「不鉴权」旧语义）；
  2. `httpauth.VerifyBearerOrAPIKey`（`Authorization: Bearer` 或 `x-api-key`）命中管理员密钥 → 放行；
  3. `TempKeys == nil` → 拒绝（`ErrUnknown`，等价旧行为）；
  4. 否则 `TempKeys.Lookup(plainKeyFrom(r))`，命中则把 `Key` 挂进请求 context。
- `tempKeyFrom(r)`：从 context 取当前请求的临时 SK（管理员密钥 / 未启用鉴权时 `false`）。
- `plainKeyFrom(r)`：取明文，`Bearer` 优先，其次 `x-api-key`（Anthropic SDK 默认头）。
- `authErrorMessage(err)`：把 `ErrExpired` / `ErrRevoked` / 其余翻译成**给使用者看的**文案
  （`this API key has expired, please ask the administrator to extend or issue a new one`
  / `this API key has been revoked by the administrator` / `missing or invalid API key`）。
- `modelAllowed(r, realm, bare)`：临时 SK 的模型准入（管理员密钥恒放行）。
- `(*Handler).touchTempKey(r, tokens, ip)`：累加使用统计。

**为什么收敛成一个函数**：`/v1/chat/completions`、`/v1/responses`、`/v1/messages`、
`/v1/messages/count_tokens`、`/v1/models`、`/status` 各有自己的鉴权包装。若每处各写一遍
「先比管理员密钥、再查临时表」，迟早会出现「某条路径忘了查临时表」（借出去的密钥打不通）
或「某条路径忘了拒临时密钥」（借出去的密钥能看账号池）的漏子。现在只有一个实现，包装函数
只决定**错误信封长什么样**（OpenAI / Anthropic）。

**为什么走 context 而不是加参数**：`chatCompletions` 内部（选号之后、日志出口）需要知道
「这次请求是谁打来的」，为它向下透传 8 层函数加参数既吵又易漏；`r.Clone(r.Context())`
（Anthropic / Responses 桥接都在用）天然保留 context 值。

### `internal/server/apiauth_test.go`（350 行）

6 个用例，覆盖三协议的完整口径：

| 测试 | 覆盖点 |
|---|---|
| `TestTempKeyAuthAllowsChat` | 临时 SK 走通 chat；成功后 `Requests=1` / `TotalTokens=2`（上游 usage）/ `LastUsedAt` 非零 |
| `TestTempKeyExpiredAndRevoked` | 过期与撤销各自 401 且文案区分；`/v1/messages` 用 `x-api-key` 同样是 401 `authentication_error`；管理员密钥不受影响 |
| `TestTempKeyModelNotAllowedChat` | 白名单不命中 → 403 `model_not_allowed`，**上游 0 次调用**、密钥 `Requests=0`；`cn:deepseek*` 前缀通配命中 `deepseek-v4-flash` 可正常调 |
| `TestTempKeyModelNotAllowedBridges` | Anthropic（403 → `permission_error`）与 Responses（`permission_error`）同口径，均 0 上游调用 |
| `TestTempKeyModelsFilteredAndStatusForbidden` | 临时 SK 的 `/v1/models` 只 1 条（白名单），管理员 3 条；`/status` 临时 SK 403 `forbidden`、管理员 200 |
| `TestTempKeyNoStoreBehavesAsBefore` | 未注入 `TempKeys` 时 `sk-` 随机串仍 401、管理员密钥照常 —— 零回归 |

### `internal/panel/apikeys.go`（249 行）

面板侧的管理接口（只做「管理动作」，不做准入）：

- `apiKeys`（列表，`nil` store → **501**，让前端明确「本实例没开这个功能」而不是显示空表）；
- `apiKeyCreate`（`name` / `ttl_hours` / `expires_at` / `models` / `note`；响应 `{ok,key,record}`，
  `key` 是**一次性明文**）；
- `apiKeyUpdate`（`Models *[]string`、`ExpiresAt *string`：**只处理请求体里出现过的字段**；
  `expires_at` 空串 = 改为永不过期）；
- `apiKeyRevoke` / `apiKeyRestore` / `apiKeyExpire` / `apiKeyDelete`（共用 `mutateKey` 外壳，
  统一 404/500 与响应形态）；
- `apiKeyModels`（转调 `p.models`，复用同一份模型目录，前端多选直接用 `id`）；
- `apiKeyView`：列表行 = `Key` + 实时计算的 `Status`。**自定义 `MarshalJSON`** 白名单输出
  字段，把 `hash` 挡在面板响应之外；零值字段（到期 / 撤销 / 最近使用 / 来源 IP）省略，
  前端对缺失字段的兜底与原状一致。
- 辅助：`parseExpiry`（先试 `2006-01-02T15:04` 按**服务器本地时区**解析——前端
  `datetime-local` 控件产出的就是无时区本地时间，按 UTC 解释会让中国用户看到「早了 8 小时」；
  再试 RFC3339）/ `decodeJSONBody`（1 MiB 上限，空体视为零值）/ `fmtExpiry` / `writeKeyErr`。

### `internal/panel/apikeys_test.go`（218 行）

3 个用例：完整生命周期（签发 → 列表 → 撤销 → 恢复 → 改期改白名单 → 立即到期 → 删除）、
参数校验与错误码（过去时间 400 / 格式错 400 / 坏 JSON 400 / 未知 id 404 / 无 store 501 /
未鉴权 401）、无到期无白名单的默认语义 + 空体 update 不报错。

其中两条**不变量**是重点断言：

1. 明文只在创建响应出现一次——列表响应里既不含明文，**连 `"key"` 字段都不存在**；
2. 面板动作直接改内存表——`store.Lookup(明文)` 立刻反映新状态（撤销 → `ErrRevoked`，
   到期 → `ErrExpired`，删除 → `ErrUnknown`）。

---

## 3. 修改文件（逐文件说明改了什么、为什么）

### `internal/server/handler.go`

**新增**：
- `Config.TempKeys *apikeys.Store`（`nil` = 未启用）；
- `withAuth` / `withAuthAnthropic` 改走 `h.authenticate`，401 文案改走 `authErrorMessage`
  （信封仍是 OpenAI / Anthropic 各自形态）。

**修改**：
- `status`：命中临时 SK → `403 forbidden`（`this endpoint is available to the administrator key only`）。
  **为什么单列一条**：`/status` 走的是网关同一把密钥，不拦就等于把账号 uid / 昵称 / 余额 /
  积分 / 模型锁全部透给借出去的人。不能指望面板鉴权来挡——它根本不在 `/panel/` 下。
- `models`：临时 SK 且白名单非空 → 用 `resolveModel(id)` + `AllowsModel` 过滤目录。
  **为什么**：Codex / Claude Code 都是「先查 `/v1/models` 再选模型」；列出了调不通的模型
  只会让使用者点下去撞 403。管理员不过滤（本来就不限）。
- `chatCompletions`：`resolveModel` 之后**立即** `modelAllowed` → 403 `model_not_allowed`。
  **为什么放在选号之前**：先占一次账号在途名额再被拒纯属浪费并发额度，也会让用量账本
  多一次无意义失败。Anthropic / Responses 桥接会把这里的 OpenAI 信封再翻译一次
  （403 → `permission_error`），三种协议口径一致。
- `chatCompletions` 出口：`defer st.done()` 之后新增一个 defer，在 `200 <= st.status < 400`
  时 `touchTempKey(r, st.totalTokens, st.clientIP)`。defer 后进先出 → 先于 `done()` 执行，
  此时 `totalTokens` / `status` 已是最终值。**只累加成功请求**：失败是上游或请求本身的
  问题，记到密钥账单上没有意义。
- import 去掉不再使用的 `httpauth`（改由 `apiauth.go` 使用），加入 `apikeys`。

### `internal/panel/panel.go`

- import `apikeys`；`Config.TempKeys *apikeys.Store`（注释写明必须与 `server.Config.TempKeys`
  是**同一个实例**，否则面板撤销后网关仍放行）；
- `routes()` 新增 8 条：`GET/POST /panel/api/apikeys`、`GET /panel/api/apikeys/models`、
  `POST /panel/api/apikeys/{id}/{update|revoke|restore|expire|delete}`。

### `cmd/server/config.go`

- 新增 `Config.APIKeys struct { File string }`（JSON 键 `apikeys`）。注释说明「开关只看
  File 是否为空——为空时沿用与 state 文件同目录的 `apikeys.json`」，即**开箱即用**，
  运维不需要为了用这个功能写任何配置。

### `cmd/server/main.go`

- `appVersion` → `1.14.0-panel`；
- 新增 `apiKeysPathFor(stateFile, configured)`：`configured` 非空则用它，否则
  `stateSibling(stateFile, "apikeys.json")`（与 `usage.json` / `output_probes.json` 同一规则：
  `state_file` 搬走，密钥表跟着搬走）；
- `apikeys.New(path)` 失败 **`log.Fatalf`**：宁可起不来，也不要静默按空表运行——否则所有
  借出去的密钥会突然 401，而管理员在面板上看到一个空列表，完全看不出原因；
- `keys.Start()` + `defer keys.Stop()`；
- 日志 `[apikeys] 临时 SK 仓库已加载: <path>（面板「密钥」页签发）`；
- `panel.Config{TempKeys: keys}` 与 `server.Config{TempKeys: keys}`（**同一实例**）；
- `restartRequiredFields` 增加 `"apikeys.file"`：路径在装配期被 store 捕获，之后每 30s
  都往那个路径写，改路径不重启会把数据写到旧文件。

### `config.example.json`

- 新增 `"apikeys": {"file": ""}`。

### `internal/panel/index.html`

- 导航新增「密钥」（`#apikeys`，位于「模型与档位」与「配置」之间）；
- `section#view-apikeys`：说明条 + 刷新 / 签发按钮、搜索框 + 状态筛选 + 计数、9 列表格；
- `#akVeil`：签发 / 编辑弹窗（名称、有效期下拉 + 自定义时刻、可用模型多选、备注、错误位）；
- `#akPlainVeil`：一次性明文弹窗（等宽显示 + 复制按钮 + 「我已保存」）。

### `internal/panel/app.js`（+304 行）

- 状态：`akAll` / `akFilter` / `akEditingId` / `akModelCache` / `akPlainKey`；
- `TITLES.apikeys = '密钥'`；`go()` 进入 `#apikeys` 时 `loadApiKeys()`；
- 渲染：`AK_STATUS` / `akMatch`（空格分词 AND 搜索 + 状态筛选）/ `akExpiryCell`（剩余
  时长优先，运维关心「还能用多久」）/ `akModelsCell`（最多 3 条 + `+N` 折叠）/ `akActionsCell`
  （按状态给不同动作：生效中给「立即到期 / 撤销」，已撤销给「恢复」，删除恒有）；
- 表格用**事件委托**（按钮由 `innerHTML` 生成，逐个绑 `onclick` 每次渲染都要重绑且易漏）；
- 弹窗：`openAkDialog` / `closeAkDialog` / `toLocalInputValue`（毫秒 → `datetime-local`）/
  `submitAkDialog`（编辑只提交到期 + 白名单 + 名称备注，不产生新明文）/ `showAkPlain`；
- `ensureAkModels` 拉一次目录填多选；`akSetSelectedModels` 对「白名单里有、目录里没有」的
  模型（下架模型或手写通配 `cn:deepseek*`）**补一个合成 option**，否则编辑保存会把它悄悄丢掉。

### `internal/panel/frontend_test.go`

- smoke 的 hash 列表加入 `"#apikeys"`（8 个视图顶层求值全部要过）。

### `README.md`

- 「新增」表加临时 SK 一行；视图表加「密钥」行；导航说明七个 → **八个**视图；
- 面板接口表加「临时 SK」分组（8 个端点）；
- 字段速查表加 `apikeys.file`；
- 新增章节 **「🔑 临时 SK（借给他人用的用户级密钥）」**：两层密钥对照表、签发（含 curl）、
  使用者怎么接（OpenAI SDK / Claude Code / Codex 三种）、白名单语法、管理与安全；
- API 端点表的鉴权规则后补一段临时 SK 的口径说明；
- 「安全与合规」补一条临时 SK 的凭据管理说明。

---

## 4. 安全设计（逐条说明「防的是什么」）

| 措施 | 防的是什么 |
|---|---|
| 只存 `sha256(明文)` | 文件泄露 / 备份泄露 / 误提交 git 都拿不到可用的密钥；摘要不可逆 |
| 明文只在创建响应返回一次，面板任何接口都不回显（连 `"key"` 字段都不存在） | 面板 JSON 会被浏览器缓存、开发者工具留存、剪贴板/截图带走——凭据碎片不该出现在这些地方 |
| 面板响应用 `MarshalJSON` 剔掉 `hash` | 同上：摘要对界面毫无用处，但它也是「撞库目标」 |
| 前缀只留 `sk-` + 8 位 | 够人工核对是哪把，长度不足以爆破 |
| 比较方式：明文 → 摘要 → 查 map | 摘要等长且不可逆，不存在「按长度/前缀时序猜明文」的利用面；也不需要逐条常量时间比较 |
| 撤销 / 到期即时生效（`Lookup` 每次实时判定，不缓存） | 「已经收回了但还能用 5 分钟」是安全事件，不是性能问题 |
| 临时 SK 进不了 `/panel/`（面板只认 `VerifyBearer` 管理员密钥） | 借出去的人不能改配置、不能加/删账号、不能看别人的用量 |
| 临时 SK 看不了 `/status`（403） | 账号池的 uid / 昵称 / 余额 / 积分 / 模型锁是管理员视图 |
| 白名单不命中在**选号前** 403 | 越权请求不消耗账号并发、不进用量账本 |
| 白名单空 = 不限制（**默认放行**） | 有意的默认值：签发时忘了选模型不该变成「什么都调不了」这种难排查的故障。要收紧就明确选模型 |
| 落盘 `tmp + rename`，权限 `0600` | 半截文件 / 断电写坏；同机其他用户读不到摘要表 |
| 损坏文件 → 启动 Fatal | 静默按空表运行会让所有借出的密钥突然 401，而面板显示空列表——排查成本远高于一次启动失败 |
| 面板 log 只记 `id` / `name` / `models` / `expires` | 日志会被收集、转发、长期保存，不该出现任何密钥材料 |
| 签发落盘失败 → 回滚内存表并返回错误 | 否则会留下一把「管理员没拿到明文、列表里却有一行」的幽灵密钥，重启后又凭空消失 |

---

## 5. 模型白名单语法

| 写法 | 含义 |
|---|---|
| （空） | 不限制，任何模型都能调 |
| `cn:deepseek-v4-flash` | 只允许 CN 域这一个模型（`realm:bare` 精确匹配） |
| `deepseek-v4-flash` | 任意域（cn / global）的这个模型（`bare` 匹配） |
| `cn:deepseek*` | CN 域下 `deepseek` 前缀的所有模型 |
| `*` | 等价于不限制 |

- `*` **只做末尾前缀通配**，不做正则、不做中缀。
- 匹配对象是 `resolveModel()` 之后的 `realm + ":" + bareModel`，即**剥离 realm 前缀后的裸名**
  与之组合——所以白名单里写 `cn:xxx` 与使用者写 `xxx`（默认 cn）等价。
- 条目在入库时去空白、去重、保序（`normalizeModels`）。
- 不命中：`403 model_not_allowed`（OpenAI 系）/ `permission_error`（Anthropic、Responses）。

---

## 6. API 契约

### 6.1 面板接口（均需管理员 Bearer）

| 方法 | 路径 | 请求体 | 响应 |
|---|---|---|---|
| GET | `/panel/api/apikeys` | —— | `{keys:[{id,name,prefix,note,created_at,models,requests,total_tokens,status,expires_at?,revoked_at?,last_used_at?,last_ip?}]}` |
| POST | `/panel/api/apikeys` | `{name?,ttl_hours?,expires_at?,models?,note?}` | `{ok:true,key:"sk-...",record:{...}}` |
| GET | `/panel/api/apikeys/models` | —— | 同 `/panel/api/models`（`{ok,models:[...]}`） |
| POST | `/panel/api/apikeys/{id}/update` | `{name?,note?,models?,expires_at?,ttl_hours?}` | `{ok:true,record:{...}}` |
| POST | `/panel/api/apikeys/{id}/revoke` | —— | `{ok:true}` |
| POST | `/panel/api/apikeys/{id}/restore` | —— | `{ok:true}` |
| POST | `/panel/api/apikeys/{id}/expire` | —— | `{ok:true}` |
| POST | `/panel/api/apikeys/{id}/delete` | —— | `{ok:true}` |

约定：
- `ttl_hours` 与 `expires_at` 同时给时 **`expires_at` 优先**（前端「自定义时刻」用它）；
  都不给 = 永不过期；`expires_at` 必须晚于现在，否则 400。
- `expires_at` 支持 `2006-01-02T15:04`（按服务器本地时区，`datetime-local` 的产出）
  与 RFC3339。
- `update` **只处理出现的字段**：不带 `models` 就不动白名单；`models: []` / `null` = 取消限制；
  `expires_at: ""` = 改为永不过期。
- `models` 省略 = 不限制；`name` 省略 / 空 = 默认「临时密钥」。
- 错误：未知 id → 404；参数非法 → 400；`TempKeys` 未注入 → 501；未鉴权 → 401。

### 6.2 网关端点（临时 SK 的行为）

| 端点 | 临时 SK |
|---|---|
| `POST /v1/chat/completions` | ✅ 需过白名单 |
| `POST /v1/responses` | ✅ 需过白名单（映射后判定） |
| `POST /v1/messages` | ✅ 需过白名单（映射后判定）；`Bearer` 与 `x-api-key` 都收 |
| `POST /v1/messages/count_tokens` | ✅（本地估算，不打上游） |
| `GET /v1/models` | ✅ 只列白名单内模型（白名单空 = 全量） |
| `GET /status` | ❌ 403 `forbidden` |
| `GET /healthz` | 无鉴权，不受影响 |
| `/panel/*` | ❌ 401（面板只认管理员密钥） |

401 文案（OpenAI 信封 `error.message` / Anthropic 信封 `error.message`）：

| 情形 | 文案 |
|---|---|
| 不存在 / 没带 | `missing or invalid API key` |
| 已到期 | `this API key has expired, please ask the administrator to extend or issue a new one` |
| 已撤销 | `this API key has been revoked by the administrator` |

**为什么分三种文案**：混成一句 `invalid api key` 会让使用者以为是自己抄错了，反复重试；
分开后对方能直接去找管理员续期或问原因。

---

## 7. 边界与「本期不做」

- ~~**不做配额类限制**~~ → **已补充「余额上限」**（后续提交，见 [`REVIEW_TEMP_SK_BILLING.md`](REVIEW_TEMP_SK_BILLING.md)
  与 [`REVIEW_TEMP_SK_QUOTA.md`](REVIEW_TEMP_SK_QUOTA.md)）：`credit_limit` > 0 且累计金额用尽 → 网关 402
  `insufficient_quota`。仍**没有** QPS / 并发 / 每日 token / 每月额度上限这类限流，也不做预付式结算。
- **不支持找回明文**：服务端只有摘要。丢了就是丢了，只能重新签发（面板上「编辑」不会改明文）。
- **不支持临时 SK 登录面板**：面板鉴权仍只认 `VerifyBearer(管理员 api_key)`。
  本期没有「子账号 / 最小权限管理员」的概念。
- **不做密钥轮换 / 自动续期**：到期即失效，续期由管理员手动改 `expires_at`（或重新签发）。
- **不计上游成本**：`total_tokens` 取上游 `usage`，不是积分/费用折算；积分仍然只记在账号维度（用量页）。
- **多实例共享**：密钥表是**本进程内存 + 单文件**，没有分布式一致性。多副本部署时各自维护
  各自的 `apikeys.json`——它不是 Redis 那套共享状态的一部分。
- **无审计日志落盘**：面板动作打在进程日志（stdout）里（`panel: 签发临时 SK id=...`），
  没有单独的操作审计文件。
- **「改动已生效但响应 500」有可能发生**：`Revoke` / `ExpireNow` / `SetExpiry` / `SetModels`
  是先改内存、再落盘。如果落盘失败（磁盘满 / 权限），内存里已经变了，面板却拿到 500。
  此时**鉴权按内存判定**（该停的确实停了），脏标记保留、下一个 30s flusher 会重试；
  管理员重复点一次同样的操作是幂等的（无变化时跳过落盘）。只有 `Create` 会在落盘失败时
  回滚，因为它的语义是「要么给你明文、要么什么都没发生」。

---

## 8. 验证

Go 工具链已就绪（go1.27.2 windows/amd64），全部检查**已实际执行**：

| 检查 | 结果 |
|---|---|
| gofmt -l ./internal ./cmd | 新增/修改文件均无输出（仓库其他文件是 CRLF，gofmt -l 会把它们全列出来，是换行符假阳性，与本次改动无关） |
| go vet ./... | exit 0 |
| go build ./... | exit 0 |
| go test ./... -count=1 | **全绿**（18 个包 ok，含新增 internal/apikeys） |
| 
ode --check internal/panel/app.js | 通过 |
| JS smoke（
ode + DOM 桩执行 pp.js，按 hash 落到 8 个视图，抓 TDZ / 顶层求值崩溃） | #taskscenter #accounts #apikeys #usage #models #config #logs #overview 全部 SMOKE OK |
| pp.js 里所有 $('id') 与 index.html 的 id 对齐 | 缺失 = 空集 |
| 人工通读全部新增/修改的 Go 源码（import 是否都被使用、重名、签名、字段名、作用域） | 通过 |

go test -race **本机跑不了**：Windows 下 -race 需要 cgo + gcc，本机没有装 C 工具链
（go: -race requires cgo）。并发正确性用 TestConcurrentUse（8 goroutine × 50 轮
Lookup/Touch/List + 并发 Revoke/Restore）在普通模式下兜底，建议在 Linux CI 补跑一次
CGO_ENABLED=1 go test -race ./internal/apikeys ./internal/server。

### 过程中修掉的两个测试问题（都是本次引入，已修）

1. **TestConcurrentUse 把「撤销生效」误判为失败**：并发里有一路在做
   Revoke → Restore，其它路在这几微秒内 Lookup 返回 ErrRevoked 是**正确语义**
   （撤销即刻生效），原断言 err != nil 直接 	.Errorf，导致必挂。改成
   err != nil && err != ErrRevoked，只保留「不得 panic / 不得出别的错」这个真正意图。
2. **新测试污染包级模型缓存**：internal/server 的 dynamicModelsCache 是包级变量，
   TestTempKey* 用的假上游对任何路径都返回聊天用 SSE，模型目录探测必然失败并写入
   5 分钟负缓存（lastFail）。旧用例 TestModelsEndpoint 自己不重置缓存，于是全包跑
   时它落在负缓存窗口里拿到空列表（models count=0），单独跑却通过——典型的顺序依赖。
   修法：在 piauth_test.go 里加统一的 
esetModelsCache(t)（进入时清 + 	.Cleanup
   再清），凡会触发 /v1/models 的用例开头调用。**不改** TestModelsEndpoint
   （那是既有用例，它依赖「上一个用例没污染缓存」这个隐式前提，改它属于顺手改无关代码；
   现在由新用例自己收拾干净，回归被消除）。

新增测试清单：

| 包 | 测试 |
|---|---|
| `internal/apikeys` | `TestCreateAndLookup`、`TestExpiry`、`TestRevokeExpireDelete`、`TestAllowsModel`、`TestPersistReload`、`TestTouchAndFlush`、`TestConcurrentUse`、`TestCorruptFileFailsFast`、`TestEmptyFileTreatedAsEmpty`、`TestCreateRollsBackOnSaveFailure` |
| `internal/server` | `TestTempKeyAuthAllowsChat`、`TestTempKeyExpiredAndRevoked`、`TestTempKeyModelNotAllowedChat`、`TestTempKeyModelNotAllowedBridges`、`TestTempKeyModelsFilteredAndStatusForbidden`、`TestTempKeyNoStoreBehavesAsBefore` |
| `internal/panel` | `TestAPIKeysLifecycle`、`TestAPIKeysValidationAndErrors`、`TestAPIKeysCreateWithoutExpiry`、`TestFrontendAppScripts`（smoke，含 `#apikeys`） |

---

## 9. 部署与使用

### 升级

1. 重新构建二进制（版本 `1.14.0-panel`）；`apikeys.file` 为新增字段，`config.json` **不必改**
   ——缺省即在 `state_file` 同目录生成 `apikeys.json`。
2. 首次启动日志会出现：`[apikeys] 临时 SK 仓库已加载: data/apikeys.json（面板「密钥」页签发）`。
3. 面板左侧出现「密钥」视图 → 「签发新密钥」。
4. 把弹窗里的 `sk-...` 复制给对方（**只显示一次**）。
5. 对方按 §1 的方式接（OpenAI / Claude Code / Codex 都行），把工具换成这把密钥即可。

### 常见操作

| 想做的事 | 怎么做 |
|---|---|
| 给对方续期 | 密钥页「编辑」→ 改到期时间（或选「永不过期」）→ 保存。**不用重发密钥** |
| 临时停用但留档 | 「撤销」（记录保留，之后可「恢复」） |
| 立刻让对方断掉 | 「立即到期」或「撤销」，下一个请求即 401 |
| 签错 / 发错人 | 「删除」（记录彻底移除） |
| 缩小权限 | 「编辑」→ 改可用模型多选 |
| 查谁在用 | 列表里的 请求数 / Token / 最近使用 / 来源 IP |

### 配置

```json
{
  "apikeys": { "file": "" }
}
```

- `file` 为空（默认）= `state_file` 同目录的 `apikeys.json`；
- 改成别的路径 → **需重启**（配置页保存后会把它列进「需重启生效」）；
- 文件内容只有摘要与元数据，`0600`，可安全备份（但要意识到它是「不可逆」的，恢复它不恢复明文）。

---

## 10. 改动文件清单

| 文件 | 类型 | 说明 |
|---|---|---|
| `internal/apikeys/apikeys.go` | 新增 | 临时 SK 存储与校验（无 HTTP 依赖） |
| `internal/apikeys/apikeys_test.go` | 新增 | 10 个用例 |
| `internal/server/apiauth.go` | 新增 | 网关统一准入层（两层密钥 + 模型准入 + 用量累加） |
| `internal/server/apiauth_test.go` | 新增 | 6 个用例（含三协议口径） |
| `internal/panel/apikeys.go` | 新增 | 面板管理接口 + `apiKeyView` |
| `internal/panel/apikeys_test.go` | 新增 | 3 个用例（生命周期 / 校验 / 默认语义） |
| `internal/server/handler.go` | 修改 | `Config.TempKeys`；`withAuth*` 改走 `authenticate`；`status` 拒绝临时 SK；`models` 过滤；`chatCompletions` 准入 + 用量累加；import 调整 |
| `internal/panel/panel.go` | 修改 | `Config.TempKeys`；注册 8 条 apikeys 路由 |
| `internal/panel/index.html` | 修改 | 「密钥」导航 + 视图 + 两个弹窗 |
| `internal/panel/app.js` | 修改 | 密钥页全部前端逻辑（+304 行） |
| `internal/panel/frontend_test.go` | 修改 | smoke hash 列表加 `#apikeys` |
| `cmd/server/config.go` | 修改 | `APIKeys` 配置块 |
| `cmd/server/main.go` | 修改 | 版本号、`apiKeysPathFor`、store 装配（Fatal/Start/Stop/日志）、双注入、重启字段 |
| `config.example.json` | 修改 | `apikeys.file` 示例 |
| `README.md` | 修改 | 新增「临时 SK」章节 + 5 处表格/说明补齐 |
