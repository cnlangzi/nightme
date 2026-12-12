# dsh — DeepSeek Harness Bridge (shared-host only)

> **Status**: 统一架构 — `Start` 与 `RunOnce` / `Review` 都走 `dsh --profile web` shared host;`dsh --profile headless` 路径已废弃。
> **Wire 协议参考**: dsh 0.2.0-rc.2 本机已装 — 实机抓包 + 仓内 `@deepseek-ai/dsh-api-gateway` / `@deepseek-ai/dsh-api-session-controller` 源码双验;`0.1.2-rc.1` … `0.2.0-rc.2` 全线 wire 字节一致,见 §0.1。
> **共享 host 设计 + 实现**: 1:N multiplexing、全局 watchdog + restart recovery;`workspace.archiveSession` 行为(repo-scoped workspace 跨 session 持久)。
> **Scope**: `internal/bridge/dsh/`
> **形态**: 一桥一端 — 全部走 shared-host web
> - `Starter.Start`(chat session,long-lived): 持有 `*Agent` 多轮
> - `Starter.RunOnce` / `Starter.Review`(一次性): 与 `Start` 同一形态,但跑完 `defer a.Close()` 走 `workspace.archiveSession` 隐藏 session row(repo-scoped workspace 跨 session 持久)
> **核心原则**: 接入底层 AI agent,**不修改 agent 本地默认配置**;nightme 只管 transport + permissions(权限默认全开)。
> **姊妹文档**:
> - [docs/bridge/dsh-api.md](./dsh-api.md) — dsh HTTP / WS 协议契约
> - [docs/bridge/claude.md](./claude.md) — stream-json transport,长生命周期
> - [docs/bridge/codex.md](./codex.md) — JSON-RPC over stdio
> - [docs/bridge/pi.md](./pi.md) — JSONL RPC over stdio
> - [docs/bridge/cli-transport.md](./cli-transport.md) — pipe / lifecycle 通用约束

---

## 0. dsh 版本约束

bridge 跟 dsh 用同一个 wire — `POST /api/<ns>/<method>` typed RPC + `WS /api/remote.mux` multiplex stream。bridge 是 consumer,不写 host side,所以**只要 dsh 的 wire 没动,bridge 就不用动**。

### 0.1 兼容性矩阵(2026-10-08 实测)

矩阵从 "rc 之间 break change" 的悲观假设改成 "源码对比 + 实机 attach" 的实测结果:

| dsh 版本 | bridge 状态 | 验证手段 | 失败模式 |
|---|---|---|---|
| **`0.2.0-rc.2`** | ✅ 支持(目标版本) | 实机抓包(2026-10-08)+ `dsh-host-webserver/lib/index.js` + `dsh-client-connection/lib/index.js` + `dsh-api-session-controller/lib/index.js` + `dsh-api-gateway/lib/index.js` 字节比对 | — |
| `0.1.7-rc.1` / `0.1.7-rc.2` / `0.2.0-rc.1` | ✅ 兼容 — wire 字节相同 | 全部 4 个 bridge-relevant 包在 `dsh-v0.1.7-rc.1` → `dsh-v0.2.0-rc.2` 之间字节一致;`dsh-api-gateway` 加了一个非 wire 的 `hasLiveClient()` 探测方法 + `dsh-api-workspace-controller` 给 macOS `osascript` 调用加了 `"hidden"` 参数,都不影响 RPC 表面 | — |
| `0.1.5-rc.1` | ✅ 兼容 — wire 没动 | `compare/dsh-v0.1.2-rc.1...dsh-v0.1.5-rc.1` 显示 0 个 `packages/` 改动;`packages/api/gateway/src/stream-protocol.ts` + `packages/client/connection/src/rpc.ts` 在两个 tag 字节一致 | — |
| `0.1.3-alpha.1` / `0.1.3-alpha.2` / `0.1.5-alpha.1` / `0.1.5-alpha.2` / `0.1.5-rc.2` | ✅ 兼容 — wire 没动 | 跨 0.1.3 / 0.1.5 alpha 链全部 doc-only release,`packages/api/` `packages/client/` 字节不变 | — |
| `0.1.2-rc.1` | ✅ 支持(原目标版本) | 实机抓包 + `dsh-client-connection/lib/browser-auth.js` 源码 | — |
| `0.1.2-rc.2`(若日后发布) | ❌ 不支持 | 见下 | 字段可能改名;`session/follow` 形状可能变 |
| `0.1.1-rc.2` 及更早 | ❌ 不支持 | — | launch token 在 `/` 上有效,但 cookie 没签,bridge `mintAuthCookie` 路径不通 |
| `0.1.0-rc.6` 及更早 | ❌ 不支持 | — | WS 走两个旧端点(`/api/events.mux` + `/api/events.host`),bridge 读 `/api/remote.mux` 直接 404 |
| `nightly` / `latest` track | ❌ 不支持 | bridge 不做版本探测 | — |

**关键事实**: `0.1.2-rc.1` → `0.2.0-rc.2` 跨 11 个 release tag(覆盖 `0.1.3-` / `0.1.5-` / `0.1.6-` / `0.1.7-` 共 5 个 alpha 链 + 4 个 rc),bridge 相关的 4 个包(`dsh-host-webserver` / `dsh-client-connection` / `dsh-api-session-controller` / `dsh-typert-registry` / `dsh-http-proxy`)在 `dsh-v0.1.7-rc.1` 之后字节相同;`dsh-api-gateway` 和 `dsh-api-workspace-controller` 有微小改动但不影响 RPC 表面(新增的 `hasLiveClient()` 探测和 macOS `osascript` `"hidden"` 参数都是本地化增强)。旧假设 "rc 之间有 break change" 是过度警告,真实情况是 dsh 团队只在内部 notes 里记录决策,wire 等公开 contract 跨多个 rc 保持稳定。

### 0.2 attach 路径 + runtime 多版本

**attach 路径**(2026-09-11 实测验证):dsh 的 dsh-auth cookie 签名 secret 持久化在 `~/.dsh/.credentials.yaml`(见 §7.1)。nightme 读这个 secret 本地签 cookie,**跳过 launch token exchange 直接 attach 到同 secret 的 dsh**(详见 §7.2)。launch token 仅在 spawn 自己 dsh 时用 — 见 §2.1 / §3.1。

**runtime 多版本**:bridge 不做版本探测,启动时按 `dsh --version` 推断 → 必须先 pin。要切换 dsh 版本直接换 npm 安装,然后重启 daemon。

### 0.3 改 dsh 版本时的流程

按 §0.4 的"反向工程方法"做差异检查 → 写新版本 wire 章节 → 改代码 → 跑测试:

1. **源码差异检查**:`gh api repos/deepseek-ai/deepseek-harness/compare/<old-tag>...<new-tag> --jq '.files | map(select(.filename | startswith("packages/")))'`。如果 `packages/api/` / `packages/client/` / `packages/web/` 出现改动,**说明 wire 变了**,需要 §0.4 重新研究 + 改 bridge;如果只 `.agents/notes/` 改了,wire 没动,bridge 不需要改。
2. **源码映射**:对改动的每个 wire 文件,从浏览器 dashboard client 调用栈反推。
3. **更新本文件**:把新版本的 wire 形状写到 §3,记录差异点。
4. **同步更新 README 的 DSH 行 + Prerequisites**。
5. **CI 测试**:`internal/bridge/dsh/host/*_test.go` 起 fake dsh subprocess,wire 形状对得上才能跑通。
6. **改 bridge 代码 + 本文件 + README 必须同一个 PR**,不能分开发布。

### 0.4 反向工程 dsh wire 的方法(2026-09-13 实机验证)

不抓包也能反推 wire。下面这套流程被用来验证 `0.1.5-rc.1` ↔ `0.1.2-rc.1` 兼容性,以及定位 §11 里 "WS 立刻断" / "`/api/respond` 实际不存在" 这类 bug。

**步骤 1:锁版本 + 拿 package.json**

```bash
# 找到本机实际跑的是哪个版本
pgrep -af dsh
cat /home/devin/.pnpm/global/5/.pnpm/@deepseek-ai+dsh@<version>/node_modules/@deepseek-ai/dsh/package.json
```

`repository.directory` 指向仓内子目录(cli 在 `apps/cli`)。

**步骤 2:GitHub compare 两 tag**

```bash
gh api repos/deepseek-ai/deepseek-harness/compare/<old>...<new> \
  --jq '{ahead_by, files: [.files[] | {filename, status, additions, deletions}]}'
```

按 `filename` 前缀过滤 `packages/` / `apps/` / `.agents/`;**wire 文件全部在 `packages/api/`、`packages/client/`、`packages/web/`**(以及 `apps/cli/`,但 CLI 不动 wire)。

**步骤 3:定位 dashboard client 入口**

bridge 复用 dsh dashboard 的 client,所以 wire 形状来自 dashboard 实际调用的代码:

```
packages/client/connection/src/   ← dashboard 用的连接层
  rpc-schema.ts                    ← envelope 校验
  rpc.ts                           ← 类型 + RpcId
  client/
    rpc.ts                         ← createWebConnectionRpc(browser caller)
    connection.ts                  ← ConnectionController 重连循环
    index.ts
  browser-auth.ts                  ← dsh-auth cookie 签名
  http-bridge.ts                   ← node:http → Fetch
```

**步骤 4:定位 server 入口**

```
packages/api/gateway/src/         ← dsh host 端 wire 实现
  stream-protocol.ts               ← RemoteStreamServerMessage / RemoteEventFrame 等 wire 类型
  stream-server.ts                 ← RemoteStreamMuxServer (WS 接收 + 心跳 + 逻辑流 dispatch)
  index.ts                         ← 挂载 /api/remote.mux + $events source 注册
  remote-error-codes.ts            ← 错误码表
packages/typert/                   ← schema 强校验(对应 bridge 看到的 gateway/arguments-invalid)
packages/session/                  ← session event log(对应 bridge 看到的 session/follow 流)
```

**步骤 5:逐字段核对**

对照 §3 列出的 bridge 假设,扫每个 wire 类型的:
- 必填字段(exactKeys / discriminated union 的 key)
- 可选字段(`?.`)
- 默认值(`as const` 配的 `DEFAULT_*`)
- 错误码(字符串字面量)

差异点直接落到 §11 troubleshooting 表 / §3.3 / §3.7 / §3.8 的"修正"行。

**步骤 6:本机验证**

```bash
# 起 dsh,自己当 client 发包
dsh --profile web --port 3080 &
sleep 3
# attach 用 cookie(见 §7.1)
curl -s --cookie "$(cat /tmp/dsh-auth-cookie)" http://127.0.0.1:3080/api/session/list
# 抓 WS
websocat ws://127.0.0.1:3080/api/remote.mux -H "Cookie: $(cat /tmp/dsh-auth-cookie)"
```

### 0.5 装错版本 / wire 漂移怎么排查

| 症状 | 原因 | 排查 |
|---|---|---|
| `dsh.host: token-exchange: HTTP 401` | 用的不是 nightme spawn 的 dsh(PATH 里另有别的 dsh) | `which dsh` + `dsh --version` |
| WS upgrade 立刻断,log 报 `unexpected Sec-WebSocket-Protocol` 或 `HTTP 400` | dsh 比 rc.1 新很多,protocol negotiation 失败 | 装回 `npm i -g @deepseek-ai/dsh@0.1.2-rc.1` |
| events 全丢,log 里全是 `dsh: mux unknown method` | dsh wire 比 bridge 假设的字段多/少 | 按 §0.4 步骤 1-3 跑 compare |
| `mint dsh-auth cookie: no Set-Cookie in response` | dsh 协议比 0.1.2-rc.1 旧,token exchange 路径不存在 | 升级 dsh 到 0.1.2-rc.1 |
| **`ws dial: unexpected EOF` 每 2s 一次**(0.1.5-rc.1 实测) | dsh server 端每 2s 发 Ping(见 §3.3);bridge 没装 pong handler,4s 内 server 收不到 pong → `socket.terminate()`(1006 abnormal closure) | 见 §3.3 + §11 |
| **`/api/respond: HTTP 404`**(0.1.5-rc.1 实测) | approval / question 回复走 `$events/result` 端点,不是 `/api/respond` | 见 §3.7 修正 |
| **`GET /health: HTTP 404`**(0.1.5-rc.1 实测) | dsh 不挂 `/health` 路由 | 见 §11 修法 |

bridge 不做硬卡(故意留软,方便先排查别的问题)。

---

## 1. dsh 是什么

[DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness) 是 DeepSeek AI 开源的 agent harness,核心口号 "everything is a plugin",由 Cordis 框架驱动。CLI 名 `dsh`,MIT 协议,主语言 TypeScript。

```bash
npx @deepseek-ai/dsh web              # 默认 Web UI,127.0.0.1:3080
pnpm dsh --profile headless "<task>"  # dsh CLI 自带的单 turn 入口(本 bridge 不用)
```

nightme 唯一接入入口是 `dsh --profile web`(HTTP+WS shared host)。每条 prompt 经 nightme 包装为一次 `session.create` + `session.prompt` + `session/follow` 订阅,dash 和 nightme session 在同一 dsh 进程内并行。

---

## 2. 入口与启动

### 2.1 spawn 配方

```bash
dsh --profile web --port 3080
```

| 旗 | 值 | 原因 |
|----|----|------|
| `--port` | 3080(显式锁) | 不依赖 dsh 默认值;3080 被占走 §2.2 fallback |
| `--port 0` | 禁止 | dsh 实机不接受,会随机到奇怪端口,与"nightme 拥有 dsh"契约冲突 |
| `--no-open` | nightme spawn 时**不**传 | 需要 dsh 把 launch URL 吐到 stdout 给 nightme 抓;开浏览器不是 nightme 的事 |

**attach-then-spawn 决策**: dsh 0.1.2-rc.1 用 `~/.dsh/.credentials.yaml` 里 `client-connection/browser-session.secret` 签 dsh-auth cookie(见 §3.1 + §7.1)。nightme 直接读这个 secret,本地 mint 出合法 cookie,跳过 launch token exchange。所以 **attach 优先**:StartSharedHost 第一步用我们 mint 的 cookie 探活 3080,验证通过就直接 attach(ownsProcess=false,不 kill 用户 dsh);不通过再扫 [3081, 3099];都失败才 spawn 自己的 dsh。

**Telemetry**: dsh launcher 读 `DSH_TELEMETRY_DISABLED` 决定要不要发自己的 telemetry,
但 shared host 是独立进程、有自己的配置(而且可能是用户自己起的、nightme 只是 attach),
所以 nightme 的 client telemetry 策略不覆盖它——bridge 不往 dsh child 里加任何 telemetry
开关。

### 2.2 端口策略

3080 是 bridge 唯一绑定的端口(`defaultDSHPort`)。`StartSharedHost` 的 `tryAttachExistingDSH` 用 mint 的 cookie 探活 3080:

```
首选 3080(显式 --port)
    ↓ TCP-dial reachable → 用 mint cookie 探 /api/session/list
    ↓    ↓ 200 OK → attach 此 dsh(共享同一个 ~/.dsh/ secret,ownsProcess=false)
    ↓    ↓ 不可达 → 失败,走 spawn 分支
    ↓ 3080 可达但 cookie 拒绝 → reclaim 3080(杀掉那个非 dsh listener)+ spawn
    ↓ spawn 成功 → owned dsh 占 3080,monitor 跑 attached/owned 双模式
```

**用户已启 dsh on 3080 的场景**: nightme attach 该 dsh,**复用其 session 历史**。session/cookie/WS 都由用户的 dsh 提供,nightme 不再 spawn 第二个 dsh。用户在 dashboard 看到的自己 session 与 nightme 跑的 session 走同一个 dsh 进程,**两者一致**。

**特例:用户 dsh 占 3080 但用的是别的 `~/.dsh/` 目录**(极少见 — 比如两个独立账户),cookie 验证失败 → `reclaimPort(3080)` 杀掉那个 listener + nightme spawn 自己的 dsh(独立 secret,独立 session 历史)。`findFreePort(base, range)` 在 prod 路径不调用,只测试用。

### 2.3 Readiness

```
spawnAndWire (host/lifecycle.go):
  cmd.Start ──→ drainStdout (parse launch URL → token) + drainStderr
              ↓
              waitForListen(ctx, port)                 # TCP-poll,每 50ms 拨号
              ↓
              mint cookie:先 mintDSHAuthCookieFromCredentials(本地 ~/.dsh/.credentials.yaml secret)
                          ↓ secret 缺失 / 不可读 fallback
                          mintAuthCookie(baseURL, token)(GET /?token=... → 303 + Set-Cookie)
              ↓
              NewWithJar(baseURL, jar)                  # 构造 *Client(RPC + Hub + Router + Control)
              ↓
              OnLifecycleInstall(cli)                   # 装 host waterfall handler(先于 WS 起来,见 §3.8)
              ↓
              WaitForDSHReady(ctx, path, attempts)      # probe workspace.create 直到 workspaceController 就绪
              ↓
              cli.Start(ctx)                            # 启 /api/remote.mux WS pumps
```

**Readiness 判定用 TCP accept,不解析 stdout 文本**:
- stdout 第一行 `dsh web: http://127.0.0.1:PORT/?token=<launchToken>` 用正则 `dsh web:\s+(http://[^\s]+)` 捕获完整 URL → `url.Query().Get("token")` 提 token
- 但**不**用 stdout 文本判定端口(以防 dsh 漂移默认端口): `--port` 旗是 nightme 传的,自己知道
- TCP-poll 捕获 kernel-accept-queue vs app-Accept race:`waitForListen` 在 `dsh.bind` 系统调用返回但 `app.Accept` 还没拉起时就能 TCP-dial 通过

`WaitForDSHReady` 探测目标是 `workspace.create`(带 workspace 绝对路径),不是 `workspace.list` —— `workspace.list` 在 dsh 0.1.2-rc.1 返 HTTP 404,只有 `workspace.create` 在启动 race 期间能触发 `workspaceController` 的 `service-unavailable` 返回,从而区分"插件还没加载"与"dsh 真的坏了"。详见 `host/client.go::WaitForDSHReady`。

`OnLifecycleInstall` 必须在 `cli.Start` 之前:dsh 在 WS upgrade 后把 `$events` ready 握手作为 host stream item 推送,dispatch 在 item 路径捕获 `clientId`(见 §3.8),不依赖 host handler 安装时序;后续 waterfall 帧才需要 host handler 已装好。

---

## 3. wire 协议(dsh 0.1.2-rc.1 实测)

### 3.1 Auth:launch token → dsh-auth cookie

dsh 0.1.2-rc.1 起**强制 per-process signed-cookie auth**:`/api/*` 和 `/api/remote.mux` 都用 `dsh-auth-<sha256(authority)>=<signed-payload>` cookie 校验,launch token 仅在初始 `GET /` 上有效。

```
GET http://127.0.0.1:3080/?token=<launchToken>
Cookie: (无)
→ 期望:
  HTTP/1.1 303 See Other
  location: /
  set-cookie: dsh-auth-<hash>=v1.eyJ2ZXJzaW9uIjoxLCJhdXRob3JpdHkiOiIxMjcuMC4wLjE6MzA4MCIs...;
             Max-Age=2592000; Path=/; HttpOnly; SameSite=Strict
```

**nightme mint 流程**(`host/lifecycle.go::mintAuthCookie`):

```
1. 新建 cookiejar.Jar
2. GET /?token=<launchToken>,CheckRedirect 限制一次跳(303 → / 后立即返回)
3. resp.Cookies() 拿到 dsh-auth-*
4. jar.SetCookies(u, cookies) 注入
5. NewRPCClientWithHTTP(baseURL, httpClientWithJar) ← RPC 用 jar
   NewStreamHubWithJar(baseURL, jar, log, ...) ← WS 用 jar
```

**为什么不 attach 到外部 dsh**: launch token 是 dsh 进程内私有,既不写文件也不暴露 API(grep `processLaunchToken` 全在内存对象上);`/proc/<pid>/environ` / `/proc/<pid>/fd` 在 Linux 上可读但 macOS 没 procfs,跨平台不可靠;即使能读到 token,外部 dsh 的 `secret` 也是 per-process 的,伪造不出 cookie。

### 3.2 HTTP RPC

```
POST /api/<namespace>/<method>          # SLASH,not dot
Content-Type: application/json
Cookie: dsh-auth-<hash>=<signed>

{
  "type":   "client-request",
  "rpcId":  "<uuid>",
  "method": "<namespace>/<method>",     # SLASH,匹配 URL path
  "payload": {                          # 强制 args 包装
    "args": { ...endpoint-specific... }
  }
}

→ 200 OK
{
  "type":   "server-response",
  "rpcId":  "<同 uuid>",
  "result": {
    "ok":    true,
    "value": {...}
  }
}
// 或:
{
  "result": { "ok": false, "error": { "code": "bad-request", "message": "...", "details": {...} } }
}
```

**关键不变量**:
- `method` 字段用 SLASH(`session/prompt`),不用 DOT(早期假设已废)
- URL path 也用 SLASH(`/api/session/prompt`),与 `method` 一致
- `payload` 必须包 `{args: ...}`,即 `args` 是 typert 的固定 entry key,不允许省略
- `rpcId` 必须 echo,dsh 用它关联请求-响应

**bridge 调用的方法**(typert 强校验,任意字段缺失就拒)。表里只列 `RPCClient` 有 typed wrapper 的方法 — bridge 不消费 `session.fork` / `session.modelCatalog` / `session.selectModel` / `commands/execute` 等:

| Method | payload.args | 备注 |
|--------|--------------|------|
| `session/create` | `{request: {workspaceId\|cwd, sessionId?, agentPreset?}}` | `workspaceId` 与 `cwd` 互斥(typert strict);`SessionCreate` 走 `PostWithReconnect` |
| `session/list` | `{_request: {cursor?}}` | **wrapper key 是 `_request`**,不是 `request`(typert 独此一家);用作 health probe + recovery |
| `session/prompt` | `{request: {requestId, sessionId, mode, content, clientTimeZone?}}` | `requestId` 必填(client-minted UUID,server 用它去重);`mode` ∈ `queue`\|`steer` |
| `session/cancel` | `{request: {sessionId}}` | best-effort,idle 时返 `session-not-found` |
| `session/follow` (stream) | `{request: {address: {kind:"session", sessionId}, assistantStream: true, maxMessages?}}` | 见 §3.3 + §3.5;`assistantStream:true` 让 dsh 在 stream 上推 process-local presentational 帧 |
| `session/control` (stream) | `(无参)` | baseline + `projection` / `queue` / `jobs` 替换帧;`modelSelection` projection 是 per-session 当前 model 的权威源,见 §3.4a |
| `workspace/create` | `{request: {path}}` | path 必须绝对;dsh 按 path dedupe,重复调返回同一 workspaceId,`created:bool` 指示是否新建;`WorkspaceCreate` + `WaitForDSHReady` 都走 `PostWithReconnect` |
| `workspace/archiveSession` | `{request: {sessionId, stopActivity:true}}` | 隐藏 session row(workspace 保留);`stopActivity` 在 archive 前停止 in-flight turn |
| `workspace/delete` | `{request: {workspaceId}}` | 删 workspace + 它所有 session;RunOnce 不用(workspace 跨 session 持久) |
| `$events/result` | `{clientId, eventId, outcome:{kind, value?\|error?}}` | waterfall(approval / question)应答回环,**不是** `/api/respond`;`exactKeys(['clientId','eventId','outcome'])` 强校验;见 §3.7 |

**per-session 当前 model 不走 RPC**:`session/control` 流的 `modelSelection` projection 是权威源,见 §3.4a。`session.modelCatalog`(host 级 catalog)bridge 不调用 — 通过 watcher 从 `session/control` baseline 拿到的 `next ?? lastUsed` 即是 per-session 当前 model。

**bridge 实现**: `host/client.go::RPCClient.Post(ctx, method, args)` 把 caller 传的 `args` 用 `wrapArgs` 包成 `{args: <args>}`,再 `methodDotsToSlashes(method)` 转 SLASH,最后 `json.Marshal` 进 `clientRequest` envelope。**caller 直接传 inner body**,不用关心 `args` 包装和 slash 转换。

### 3.3 WebSocket: `/api/remote.mux`

dsh 把 `/api/events.mux` + `/api/events.host` 合并成单一 `/api/remote.mux`,wire 改成自定义 JSON 帧,**不再是 gorilla server-push**。源:`packages/api/gateway/src/stream-protocol.ts` + `stream-server.ts`(`RemoteStreamMuxServer`)。

**升级握手 cookie quirk**: Go stdlib `cookiejar.Jar.Cookies(wsURL)` 对 `ws://` 永远返空(实现里 `if u.Scheme != "http" && u.Scheme != "https" return cookies`)。`host/stream.go::connectAndServe` 用 `websocket.NewClient` + 手工把 `Cookie: name=value` 头塞到 upgrade request 上。

**子协议 quirk**: dsh 用 `ws` 库严格校验 `Sec-WebSocket-Protocol`,只接受空或不认识的子协议;带自定义值返 `Invalid Sec-WebSocket-Protocol header` 400。**bridge 永远不设 `Sec-WebSocket-Protocol`**,让 `Dialer` 协商到 "no protocol"。

**Heartbeat / Pong(dsh gateway `RemoteStreamMuxServer` 自带,bridge 必须适配)**:

dsh server 端 `RemoteStreamMuxServer` 在第一笔 upgrade 后启动 `setInterval`:
```ts
// stream-server.ts
const DEFAULT_WEBSOCKET_HEARTBEAT_INTERVAL_MS = 2_000
const MAX_MISSED_HEARTBEATS = 2
// 每 2s 给每条 ws 发 ping,missed 计数 +1;missed >= 2(4s 没收 pong)→ socket.terminate()
// 注意:terminate() 不发 close frame,client 看到 close 1006(abnormal closure)
```

bridge `connectAndServe` 当前用 gorilla `websocket.NewClient`,**没有装 PingHandler**,4s 后 server terminate 这条 ws,client `readLoop` 拿到 `close 1006 (abnormal closure): unexpected EOF`。症状:`dsh.host: mux loop iteration failed err=ws dial ...: unexpected EOF retry_in=8s`,然后 WS 重连,再 4s 又断,自激循环。

**修法**(`host/stream.go::connectAndServe`):
```go
conn.SetPingHandler(func(appData string) error {
    return conn.WriteControl(websocket.PongMessage,
        []byte(appData),
        time.Now().Add(time.Second))
})
conn.SetReadDeadline(time.Now().Add(60 * time.Second))
// 同时给 readLoop 加 SetReadDeadline 后 reset,见 §6.x
```

**帧类型**(canonical):

```ts
// packages/api/gateway/src/stream-protocol.ts
type RemoteStreamServerMessage =
  | { type: 'item';  streamId; value? }   // 业务帧;value 是 endpoint-specific union
  | { type: 'end';   streamId }            // 流结束
  | { type: 'error'; streamId; error:{code, message, details} }
```

注意:**没有 `ready` / `waterfall` / `cancel` 这些顶层 frame 类型**。`ready`/`emit`/`waterfall`/`cancel` 是 `$events` 这个特定 endpoint 在 `item.value` 里 yield 的 discriminated union(`RemoteEventDownlinkFrame`),不是 mux frame 类型。

**bridge 翻译路径**(已正确,2026-09-13 复核):
- `RemoteStreamServerMessage` 的 `type` ∈ `{item, end, error}`
- bridge `dispatch` 只看 `type === 'item'`(其他两个只是流边界,不需要翻译)
- `item.value` 是 endpoint-specific union,再走 `translateSessionEvent` 或 `translateHostEvent` 按 value.type 分派

**严格校验**: `parseRemoteStreamClientMessage` 对 `open` 强制 `exactKeys(type, streamId, endpoint, payload)` — 任何额外字段返 `invalid Remote stream request` 然后 `socket.close(1008, 'invalid Remote stream request')`。

**两类逻辑流共享一条物理连接**:

| streamId | endpoint | 用途 |
|----------|----------|------|
| `host-$events`(固定) | `$events` | daemon-global Host lifecycle 帧(emit / waterfall / cancel) |
| `sess-<N>`(bridge mint) | `session/follow` | 单 session event 流,每个 active session 一个 |

**$events stream** payload(`REMOTE_EVENT_STREAM_PAYLOAD = { args: {} } as const`,严格空对象):
```jsonc
{
  "args": {}
}
```

**session/follow stream** payload(typert 强校验):
```jsonc
{
  "args": {
    "request": {                        // ★ 套 request wrapper(不是平铺 address)
      "address": {kind:"session", sessionId:"session-<uuid>"},
      "assistantStream": true,          // ★ dsh 0.1.5+ 起要开,走 process-local presentational 帧
      "maxMessages": 50                 // optional
    }
  }
}
```

`assistantStream: true` 让 dsh 在 stream 上推 `assistant-stream` 类型的 frame,内含 `assistant/chunk` 增量(`host/stream.go::translateSessionEvent` 的 `"assistant-stream"` 分支)。durable follow events 的 `assistant/chunk` 在 stream 关闭时不重发,要走 `session.history` 拿。

### 3.4 $events stream items

dsh 0.1.2-rc.1 在 `openRemoteEvents` / `broadcastRemoteEvent` / `startRemoteEvent` 三处 push 不同 item shape:

```jsonc
// 首帧
{ "type": "ready",     "clientId": "<uuid>", "host": {"home": "/Users/geax"} }

// 广播 Cordis event(无 id,args 数组)
{ "type": "emit",      "event": "api-session/status",
  "args": ["session-xxx", true] }

// 作用域 event(待回应,有 eventId)
{ "type": "waterfall", "event": "approval/asked",
  "eventId": "<uuid>", "agentId": "<uuid>", "request": {...} }

// server-side cancel 一个 waterfall
{ "type": "cancel",    "eventId": "<uuid>" }
```

bridge 翻译(`host/stream.go::translateHostEvent`):
- `emit` → `method=event, rpcID=""`,payload 包 `{args:[...]}`
- `waterfall` → `method=event, rpcID=eventId`,payload 包 `{agentId, request}`
- `cancel` → `method="host/cancel", rpcID=eventId`,payload 包 `{eventId}`
- `ready` → dispatch 在 host-stream item 路径捕获 `clientId`(`host.SetHostClientID`)+ log(`dsh.host: mux ready clientId=...`),不进 translateHostEvent

### 3.4a `session/control` stream items

dsh splits the per-session model surface into two pieces:

- `session.modelCatalog`(无参,host-wide)— `/model` picker 的 catalog feed,不报 per-session 当前 model
- `session/control`(stream,host-wide)— per-session 的 `modelSelection` projection 是权威源

```
首帧 baseline:
{ "type":"baseline",
  "value":{
    "queues":   { <sid>: [...queued items] },
    "jobs":     { <sid>: [...jobs] },
    "projections":{
      <sid>:{
        "asOfSeq": <int64>,
        "values": {
          "modelSelection":{
            "lastUsed": {provider, model, reasoningEffort?} | null,
            "next":     {provider, model, reasoningEffort?} | null,
          },
          ... 其他 projection keys(dsh 0.1.5-rc.1 还会扩 inbox / imageLimits 等)
        }
      }
    }
  }
}

后续增量帧:
{ "type":"projection", "sessionId":"<sid>", "key":"<projection-key>",
  "value":<projection-specific shape>, "seq":<int64> }
{ "type":"queue",      "sessionId":"<sid>", "items":[...], "seq":<int64> }
{ "type":"jobs",       "sessionId":"<sid>", "jobs":[...],  "seq":<int64> }
```

**bridge 解析**(`host/stream.go::translateControlFrame`):

- `baseline` → 喂给 `host/control_projection.go::controlProjection.ApplyBaseline`;每 session 解出 `modelSelection` 的 `next ?? lastUsed`,缓存在 `bySess[sessionID].resolve`
- `projection`(`key=="modelSelection"`)→ `ApplyProjection(sessionID, "modelSelection", resolved)`,**只解码 modelSelection 这一种 key**;其他 projection key 走 RawMessage 不解码(forward-compat)
- `queue` /`jobs` → 不解码,只透传 Raw 给 host,host 暂不消费

**bridge 消费**(`dsh/control_projection.go::registerControlProjection`):

每个 driver 在 handshake 后调 `cli.WatchSessionModel(sessionID, onSessionModelChanged)`。callback 同步触发一次(fresh=true 带当前 `resolve`),后续 projection 增量触发 fresh=false。driver 把 `modelSelection.next ?? lastUsed` 当作 `EventAgentReady.Model` 的权威值;用户在 dashboard picker 切 model → dsh 发 projection 增量 → bridge 重发 `EventAgentReady` 让 runtime `SetModel` 看到新值。

**为什么不用 `session.modelCatalog.default`**:`session.modelCatalog` 返的是 host `agentDefaultModel.currentSelection()`,**没** 跟特定 session 绑定。一个用户可以给某个 session override model(走 `session/selectModel` + `model/selection` 事件),host `default` 不变但该 session 实际用的是 override 后的 model。要拿 per-session 真值必须读 `modelSelection` projection。

### 3.5 session/follow stream items

typert `SessionFollowFrame` 一帧:

```jsonc
// 初始 snapshot
{
  "type": "snapshot",
  "header":     {version, id, createdAt, cwd?, parentSession?, ...},
  "cursor":     <lastSeq>,
  "records":    [{type:"event", event:{...}}, {type:"chunks", event:{...}}],
  "hasMore":    <bool>,
  "projections": {asOfSeq, values:{...}}
}

// 增量 event
{
  "type": "event",
  "event": {
    "type":   "<discriminator>",     // 见下表
    "seq":    <int64>,
    "time":   <int64 unix millis>,
    "data":   {...payload-specific...},
    "ignorable":     <bool?>,
    "sourceEventSeqs":<int[]?>,
    "surfaceOp":     "append"|{op:"replace",start,end}?
  }
}
```

**session event.type 判别子**(bridge `isSessionEventType` 白名单 + `dispatch.go::standardRegistry` 注册的 handler):

| event.type | 含义 | bridge 处理 |
|------------|------|--------------|
| `assistant/chunk` | 流式 chunk | `handleAssistantChunk` 按 `chunk.type` 分流(见下) |
| `assistant/message` | 完整 message | `handleAssistantMessage` |
| `tool/call` | 工具调用开始 | `handleToolCall` |
| `tool/result` | 工具调用结果 | `handleToolResult` |
| `turn/start` | 一次 turn 开始 | `handleTurnStart`:清 turn 状态 |
| `turn/end` | 一次 turn 结束 | `handleTurnEnd`:`EventResult` + `EventDone{Reason:"settled"}` |
| `step/start` | 模型推理+工具链一次 | `handleStepBoundary`:统计 ttft/tok-s,不 emit |
| `step/end` | 同上 | `handleStepBoundary`:统计 |
| `user/message` | 用户消息回显 | `handleUserMessageEcho`:丢弃(runtime 已从 inbound 知道) |
| `session/title` | session 标题 | `handleSessionTitle` |
| `session/title-llm-request` | 标题 LLM 请求中 | `handleDebugOnly`(静默) |
| `request/header` | 推理 header | `handleDebugOnly`(静默) |
| `request/context` | 上下文注入 | `handleDebugOnly`(静默) |
| `system/message` | system prompt 注入 | `handleDebugOnly`(静默) |
| `agent/inbox/spliced` | turn inbox splice | `handleDebugOnly`:log,不 emit |
| `compaction/end` | 上下文压缩完成 | `handleCompactionEnd`(静默) |
| `todo/write` | 任务条更新 | `handleTodoWrite`:`applyTodoProjection` |
| `todo/update` | 任务条更新(dsh 未发) | `handleTodoUpdate`:no-op,提前注册 |
| `todo/delete` | 任务条删除(dsh 未发) | `handleTodoDelete`:no-op,提前注册 |
| `approval/asked` | approval 审计 echo | `handleApprovalAsked`:audit echo,**不是** respondable gate — 真正的 replyable gate 在 host `$events` waterfall 上的 `approval/request`,见 §3.8 |
| `approval/decided` | approval 决议 echo | `handleApprovalDecided`:emit `EventAgentPermissionSettled`,runtime PATCH 卡片 |
| `permission/preset` / `sandbox/mode` / `approval/policy` | dsh 内部状态 | `handleDebugOnly`(静默) |

注:`usage` **不是**顶层 event.type,是 `assistant/chunk` 内部的 `chunk.type`(见下表)。若真来一个顶层 `usage` 帧,不在白名单,会走 `recordAndCountUnknown` + warn。

**`assistant/chunk` 内部 `chunk.type` 子分派**(dsh 0.1.2-rc.1 实机抓):

| chunk.type | 含义 | bridge 处理 |
|------------|------|--------------|
| `block-start` | ContentBlock 开始,`blockType` ∈ `text`/`tool-call`/`image`/`tool-result` | 累积,不发 event |
| `text-delta` | 文本流片段 | 累加 `textBuf[idx]`,**不**逐 delta emit(避免飞书卡刷屏) |
| `reasoning-delta` | 思考流片段 | 累加 `reasoningBuf[idx]`,**不** emit |
| `block-end` | ContentBlock 收尾,`block.text` 整段定型 | `block.type=="reasoning"` 时整段 emit 一条 `[思考] ...` |
| `tool-call-delta` | 工具参数 JSON 增量 | 累加 |
| `usage` | chunk 流结束时的 usage | 静默(汇总) |
| `finish` | 推理 finish | 静默 |

### 3.6 typert 严格校验

dsh 0.1.2-rc.1 的 `@deepseek-ai/dsh-api-gateway` 用 `assertExactArguments(args, descriptor, endpoint)` 校验:

```ts
const expected = new Set(descriptor.parameters.map(p => p.wire))
const extra    = Reflect.ownKeys(args).filter(k => !expected.has(k))
const missing  = [...expected].filter(k => !Object.hasOwn(args, k))
if (extra.length || missing.length) throw "gateway/arguments-invalid"
```

**对 bridge 的影响**:
- 任何 wire 字段漂移立即返 `bad-request: missing "X"; unexpected "Y"`,把字段对一遍 dsh-api-gateway/lib/types/* 即可
- `session/list` 的 wrapper key 是 `_request`(typert descriptor 用 `_request` 命名),不是其他 session.* 的 `request`
- `session/prompt` 缺 `requestId` 返 `gateway/input-invalid: wire field "request" failed boundary validation`
- `session.prompt mode=""` 返 `bad-request: invalid input: expected "queue"`
- extra 字段(typert 未声明的)严格拒 — `requestId` 之外的 `requestIdLike` 字段都算 extra

### 3.7 waterfall result 回环

dsh 把 approval / AskUserQuestion 的回复搬到 host `$events` waterfall 流上,回复走 typed RPC `POST /api/$events/result`(endpoint `$events/result`)。canonical wire(`packages/api/gateway/src/stream-protocol.ts::parseRemoteEventResult`):

```ts
const REMOTE_EVENT_RESULT_ENDPOINT = '$events/result'

interface RemoteEventResult {
  readonly clientId: RemoteEventClientId      // 从 $events 首帧 ready.clientId 取
  readonly eventId: RemoteEventId             // 从 waterfall 帧 eventId 取
  readonly outcome:
    | { readonly kind: 'next' }                                    // 让下一个 listener 接手
    | { readonly kind: 'result'; readonly value?: unknown }        // 返回给调用方
    | { readonly kind: 'rejected'; readonly error: {               // 拒绝
        readonly name: string
        readonly message: string
        readonly code?: string
        readonly details?: unknown
      } }
}
```

调用方式(标准 typed RPC):

```jsonc
POST /api/$events/result
{
  "type":   "client-request",
  "rpcId":  "<client-minted>",
  "method": "$events/result",
  "payload": {
    "clientId": "<from ready frame>",
    "eventId":  "<from waterfall frame>",
    "outcome":  { "kind": "result", "value": <"allowed-once" | "rejected" | QuestionAnswer> }
  }
}
→ { type:"server-response", rpcId:"<echoed>", result:{ok:true,value:undefined} }
```

`exactKeys(['clientId','eventId','outcome'])` 强校验三字段,缺一即拒。`clientId` 必须来自本连接 `$events` 首帧 ready,`eventId` 必须来自待回复的 waterfall 帧。

**bridge 回复**(`session.go::SendPermission`):回复恒走 host waterfall。

| 回复方法 | 端点 | envelope |
|---|---|---|
| `RPCClient.SendWaterfallResult` | `/api/$events/result` | 标准 `client-request` + `method:"$events/result"`,`payload.args={clientId, eventId, outcome:{kind, value}}` |

- `clientId` 由 `host/host_state.go::SetHostClientID` 在 dispatch 路径捕获(见 §3.8),`eventId` = waterfall 帧的 `eventId`(即 `frameRpcID`)。`SendPermission` 在 `clientID == ""` 时直接报错,不发出请求。
- dsh 0.1.2-rc.1 起 mux 顶层 `approval/requested` / `question/requested` 不再发,`/api/respond` 端点也不存在(dsh 只 export `REMOTE_EVENT_RESULT_ENDPOINT = '$events/result'`)。唯一能开 permission 的入口是 host waterfall(见 §3.8)。

rejection 用 `outcome:{kind:'rejected', error:{name,message,code,details}}`;allow-then-fall-through 用 `outcome:{kind:'next'}` 让下一个 plugin listener 接手。

**按 eventId 精确应答**:每条 waterfall 请求在 bridge 侧有一个稳定 key `dsh:<frameRpcID>`(`frameRpcID` 是 waterfall 帧的 `eventId`),由 `handleApprovalRequested` / `handleQuestionRequested` 在 emit `EventAgentPermission` 之前写进 `AgentPermissionRequest.RequestID`。卡片把这个 key 带回来,`driver.SendPermissionFor(requestID, answer)` 按 key 找到那一条,用它自己的 `pendingQuestions` 构造 envelope,POST 成功后按 id 把该条目从 `pendingOrder` 移除 —— 队列里排在它前面的死条目不会吃掉这次回答。

| 方法 | 路由 | 未命中 |
|---|---|---|
| `SendPermissionFor(requestID, answer)` | 按 key 精确应答 | 返回 `agent.ErrNoPendingRequest`,不改状态、不发 POST |
| `SendPermission(resp)` | FIFO,答 `pendingOrder[0]` | 返回 `dsh: no pending approval to answer` |

POST 失败时条目留在队列里,重试点击仍按同一个 key 路由;5 分钟看门狗(`permissions.go::permissionTimeout`)是兜底。

**清理点**:以下四个时机把挂起条目本地丢弃,**不** POST `$events/result` —— host 侧自己会 cancel 或超时收尾,重复回环可能报错或产生第二次结果。

| 清理点 | 触发 |
|---|---|
| `Stop` | 用户 `/stop`,`session.cancel` 被 host 接受 |
| `Reset` | 用户 `/new`,旧会话连同它提出的请求一起消失 |
| `Close` | bridge 关闭 |
| `turn/end{stopReason:"abort"}` | host 侧中止了这一轮 |

丢弃的条目数与 key 列表写在 `dsh: dropped pending requests` 的 warn 日志里。

**PostEnvelope dual-decode**:`RPCClient.PostEnvelope`(`client.go::PostEnvelope`)对 200 响应同时认两套 envelope:`{type:"server-response", result:{ok:true}}`(dsh 0.1.2-rc.1+ 标准)与 `{accepted:true}`(dsh 0.1.2-rc.1 之前 receipts)。`/api/$events/result` 走这里 — 0.1.2-rc.1+ 实际只走 standard,legacy 双认是兜底。

**对 `/review` 的影响**:RunOnce / Review 用 `autoAllowRunOncePermission`(`starter.go::autoAllowRunOncePermission`)不调 respond,主流程 OK;review agent 跑 `bash` / `edit` 之类需 approval 的工具调用会卡在 5min decline watchdog(`permissions.go::pendingApprovals`)。

---

### 3.8 Host waterfall wire

dsh 把 `approval` + `AskUserQuestion` 都搬到了 host `$events` waterfall 流上 — 不再走 mux 顶层 method。源码依据(`packages/api/gateway/src/index.ts` + `stream-protocol.ts`):

- `@deepseek-ai/dsh-user-approval/lib/index.js::ApprovalService.request` → `ctx.waterfall("approval/request", req, …)`
- `@deepseek-ai/dsh-user-questions/lib/index.js::UserQuestionService.ask` → `ctx.waterfall("user-questions/request", request, …)`
- gateway `consumeRemoteEvents` 把 waterfall 转成 `RemoteEventInvocationFrame`,作为 `$events` logical stream 的 `item.value`

waterfall 帧形状(`RemoteEventInvocationFrame`,在 `$events` 的 `item.value` 里):

```ts
{
  readonly type: 'waterfall',
  readonly event: 'approval/request' | 'user-questions/request' | ...,   // 业务名
  readonly eventId: RemoteEventId,        // 唯一 correlation key;同时作为 $events/result 的 eventId
  readonly agentId: RemoteEventAgentId,   // 顶层 demux key(wire 上一定在)
  readonly request: Record<string, unknown>  // 已剥过 agent/signal,见下
}
```

`host/stream.go::translateHostEvent` 把它翻译成 bridge envelope:

```
waterfall → (method=<event>, rpcID=eventId, payload={agentId, request})
```

**关键修正(2026-09-13 实测)**:gateway 在发送前调 `projectRemoteEventRequest(value, subject)`,**显式把 `agent` 和 `signal` 字段从 `request` 里剔除**:

```ts
// packages/api/gateway/src/stream-protocol.ts
export function projectRemoteEventRequest(value, subject): ProjectedRemoteEventRequest {
  if (!isPlainRecord(value) || !Object.hasOwn(value, 'agent') || value.agent !== subject) {
    throw new TypeError('api gateway: Remote event request must carry its scoped Agent directly')
  }
  for (const key of Reflect.ownKeys(value)) {
    if (key === 'agent' || key === 'signal') continue
    request[key] = Reflect.get(value, key)
  }
  return { request, ...(signal === undefined ? {} : { signal }) }
}
```

所以 **bridge docs 旧版说的 "request.agent.id == sessionId 就是 demux key" 在 0.1.5-rc.1 wire 上是错的** — `request.agent` 根本不存在。demux 必须用 frame 顶层 `agentId` 字段。

| event | wire 上 `request` 的内容 |
|---|---|
| `approval/request` | `{toolName: string, callId?: ToolCallId, reason?: string}`(没有 `agent`,没有 `signal`) |
| `user-questions/request` | `{questions: AskUserQuestionItem[]}`(没有 `agent`,没有 `signal`) |

**bridge 适配**(`internal/bridge/dsh/host_waterfall.go`):

- `installHostHandler` 由 `init()` 注册进 `host.SetLifecycleInstall`,在 Client 构造时(`spawnAndWire` / `tryAttachExistingDSH` 调 `host.OnLifecycleInstall(cli)`,先于 `cli.Start`)一次性装全局 `cli.SetHostHandler(hostWaterfallHandler)`,幂等
- `hostWaterfallHandler` 按 frame 顶层 `agentId` 字段查 `hostWaterfallBySess map[sessionID]*driver` → `driver.handleHostFrame`(注意:**不要从 `request.agent` 读**,wire 上没有)
- `driver.handleHostFrame` 把 waterfall envelope 适配成 mux envelope,调用现有的 `handleApprovalRequested` / `handleQuestionRequested`(`internal/bridge/dsh/permissions.go`),后者用同一份 `pendingApprovals` / `pendingQuestions` FIFO,reply key 仍是 waterfall 的 `eventId`
- 每条请求的 key 是 `dsh:<eventId>`;卡片带 key 回来时按 eventId 精确应答,见 §3.7
- 回复走 `/api/$events/result`(`$events/result` 标准 typed RPC,见 §3.7),不是 `/api/respond`
- **clientId 捕获不变量**:dsh 把 `$events` ready 握手作为 host stream item 推送(`{type:"item", streamId:"host-$events", value:{type:"ready", clientId, host}}`)。`host/stream.go::dispatch` 在 host-stream item 路径解出 `value.clientId` 调 `host.SetHostClientID`,**早于** `invokeOnHost` 把帧交给 host handler。在 dispatch site 捕获保证它一定被记下,不依赖 host handler 的安装时序。`SendPermission` 读 `host.GetHostClientID()` 作 `/api/$events/result` 的 `clientId`,空则直接报错不发出请求(见 host/host_state.go)。

**为什么 mux 顶层 method 不再发**:旧 wire `approval/requested` / `question/requested` 在 0.1.0-rc.6 时代是 mux frame,0.1.2-rc.1 改成 Cordis waterfall 后不再发。`handleMuxFrame` 的兜底分支对任何 straggler 仍会 `recordAndCountUnknown` + warn(`"dsh: mux legacy method dropped"`),不进 permission 路径。

---

## 4. bridge 架构

### 4.1 包结构

```
internal/bridge/dsh/
├── doc.go                 # package doc
├── starter.go             # Starter + Info(ModeJSONIO) + Detect + Start + RunOnce + Review
├── session.go             # driver:host.Client 接入 + handshake + SendPermission + pending approval/question FIFO + closeOnce
├── handle_mux.go          # handleMuxFrame 顶层 method 分发 + isSessionEventType 白名单 + replaySnapshot
├── dispatch.go            # 声明式 eventRegistry + dispatcher + standardRegistry(handler 注册表)
├── translate.go           # sessionEventEnvelope 翻译 + assistant chunk/message 流式状态机
├── permissions.go         # approval/question 请求处理 + registerApproval 5min timeout watchdog
├── host_waterfall.go      # host $events waterfall demux + installHostHandler(经 SetLifecycleInstall)+ handleHostFrame
├── protocol.go            # wire 类型(mux frame / approval / question payload)
├── state.go               # wireState:多源真相(lastSeq / 工具 / 任务 projection)
├── control_projection.go  # driver 侧 session/control modelSelection watcher 注册(WatchSessionModel)
├── api/
│   └── bridge.go          # api.Bridge 接口适配(Respond 等)
├── relay/                 # dashboard relay(mux pump + 历史回填)
│   ├── relay.go           # relay 主循环 + ReplaceGlobal hook 重订
│   ├── backfill.go        # session 历史回填
│   ├── session_state.go   # relay 侧 session 状态
│   ├── page.go            # 分页
│   └── helpers.go         # 工具
├── host/                  # shared host 子包
│   ├── client.go          # HTTP RPC client(POST /api/{ns}/{method},args 包装,slash 转换,PostWithReconnect)
│   ├── stream.go          # WebSocket client(单 /api/remote.mux,generation 跟踪,翻译,PingHandler+readDeadline)
│   ├── router.go          # per-session 路由 + pending chan string 表 + hostHandler + Snapshot/Enumerate
│   ├── lifecycle.go       # spawn + cookie mint(本地 secret + launch-token fallback)+ runMonitor(attached/owned)+ tryRespawn
│   ├── ensure.go          # lazy 一次性 Start 全局 host(sync.Once)
│   ├── health.go          # 周期性 session.list health probe(strikes → SIGKILL)
│   ├── host.go            # Client 外观(RPC + Hub + Router + Control)+ RecoverSubscriptions + ReplaceGlobal hooks
│   ├── host_state.go      # host $events ready frame 的 clientId capture(SetHostClientID/GetHostClientID)
│   ├── install_hook.go    # OnLifecycleInstall / SetLifecycleInstall:在 Client 构造时装 host handler
│   ├── control_projection.go  # session/control stream modelSelection 解析 + watcher store
│   ├── control_wire.go    # control stream wire 类型(baseline / projection / queue / jobs)
│   ├── port_reclaim_unix.go      # 跨平台端口回收(占 3080 非 dsh 时 kill)
│   └── port_reclaim_windows.go
├── host/host_test.go              # StreamHub + Router + RPCClient mock(含 SendWaterfallResult / Respond wire 锁)
├── host/wire_e2e_test.go          # 真 dsh RPC e2e(门控 wire_e2e + NIGHTME_TEST_DSH_URL)
├── host/wire_ws_e2e_test.go       # 真 dsh WS 全流程(auth mint → mux → session.prompt → 翻译)
├── host/wire_waterfall_e2e_test.go # 真 dsh waterfall / approval / question e2e
├── host/auth_mint_test.go         # cookie 签名 byte-for-byte 验证(§7.1 fixture)
└── *_test.go                      # session/dispatch/translate/state/permissions/handle_mux/starter/handshake 单测
```

### 4.2 HTTP layer(`host/client.go`)

```
caller                                  wire
session.Prompt(cwd)                      args
  ↓ cli.RPC.Post(ctx, "session.prompt", {request: {cwd, ...}})   ← 业务字段
RPCClient.Post
  ↓ wrapArgs  →  {args: {request: {cwd, ...}}}                    ← typert 包装
  ↓ methodDotsToSlashes → "session/prompt"                        ← slash
  ↓ Marshal(clientRequest{type, rpcId, method, payload})           ← envelope
  ↓ http.NewRequestWithContext("POST", baseURL+"/api/session/prompt", body)
  ↓ httpClient.Do(req)        ← jar 自动带 dsh-auth cookie
  → rpcResponse → Result.OK / Result.Error
```

`wrapArgs` 与 `methodDotsToSlashes` 是 wire-drift 的两个吸收点 — caller 不必关心。

#### 4.2.1 Caller-side retry on transient transport errors(`PostWithReconnect`)

`RPCClient.PostWithReconnect` wraps `Post` with a retry loop keyed off `isTransientTransportError`. The watchdog in §5.4 respawns dsh forever, but every respawn creates a transient window where dsh is unreachable; a single-shot `Post` then surfaces `connection refused` to the caller even though the watchdog will bring dsh back within seconds. `PostWithReconnect` is the bridge-side counterpart to that watchdog retry curve.

```
RPCClient.PostWithReconnect(ctx, method, args)
  → callWithReconnect (7 attempts, ~31.5s budget)
      ↳ attempt N>0 等待 respawnDelay(N-1) (500ms, 1s, 2s, 4s, 8s, 16s; cap respawnBackoffMax=30s)
      ↳ 每次调 Post(method, args)
      ↳ 错误分类:
          - 透传: nil / 业务级 (HTTP 5xx / JSON decode / rpcId mismatch / Result.Error) → 立即返回
          - 透传: ctx.Err() 在 wait 期间触发,但 lastErr != nil → 返回 lastErr(诊断价值更高)
          - 透传: ctx.Err() 在 wait 期间触发,lastErr == nil → 返回 ctx.Err()
          - 重试: transport 瞬态(connection refused / reset / io.EOF / io.ErrUnexpectedEOF)→ 等 respawnDelay 后再来一次
```

契约:

| 信号 | 行为 |
|---|---|
| `connection refused` / `connection reset`(substr) | 瞬态,重试 |
| `io.EOF` / `io.ErrUnexpectedEOF`(via `errors.Is`) | 瞬态,重试 |
| HTTP 5xx / `gateway/input-invalid` / `rpcId mismatch` / `Result.Error` / `JSON decode` | **非**瞬态,立即返回(caller 自己处理) |
| ctx 在 backoff wait 期间 cancel,且已经观察过瞬态错误 | 返回 lastErr(具体诊断),不是 `ctx.Err()` |
| ctx 在 backoff wait 期间 cancel,且还没观察到任何错误 | 返回 `ctx.Err()` |
| `no such host` (DNS 失败) | **非**瞬态;baseURL 配错或 resolver 坏,等也白等,且 dsh client 永远指 127.0.0.1,这是死分支 |

retry 上限 = `reconnectMaxAttempts = 7`。原因:第 7 次 attempt 没有自己的 wait,前面 6 次 wait 累计 0.5+1+2+4+8+16 = 31.5s;第 8 次 attempt 的 wait 是 `respawnDelay(7) = 30s`(已经撞 `respawnBackoffMax` cap),加了之后总预算 61.5s,跟"31.5s 预算"的契约不一致。7 是守住 ~31s 的硬上限。

调用方契约:`WorkspaceCreate` / `SessionCreate` 走 `PostWithReconnect`,`session.create` 在 `session.go::createFreshSession` 也走它。其他 raw `Post` 调用(`session.prompt` / `session.history` / `session.modelCatalog` / `session.list`)保持单次 — 它们在 dsh 已经可用的稳态运行,不需要 respawn-window 重试。

幂等性:重试场景下,**`workspace.create` 是 server-side 幂等的**(dsh 按 path dedupe,重复调返回同一个 workspaceId,`created:false`);**`session.create` 不是**(server 按调用顺序 commit,transport-level 失败但 server 实际已 commit 时,重试会开第二个 session,旧 sessionId 丢失,产生孤儿 row)。后续 caller 想严格幂等,可在 `SessionCreateOpts` 里预分配 `SessionID`(字段已存在,server 在新 create 时会 honor)。

### 4.3 WebSocket layer(`host/stream.go::StreamHub`)

单物理连接 + 多逻辑流。核心不变量:

| 不变量 | 怎么保证 |
|--------|----------|
| 单写者 | `writeLoop` goroutine 独占 `conn.WriteMessage`;其他 goroutine 走 `writeCh` 排队 |
| 多读 OK | 实际只一个 `readLoop` goroutine,`dispatch` 同步分派 |
| 拒绝并发 `WriteMessage` | `writeLoop` 是 `WriteMessage` 唯一调用方;gorilla 内部 state 不并发安全 |
| 重连重开所有 sub | `connectAndServe` 每次 dial 完扫 `h.sessions`,mint 新 streamId 重新发 `open` 帧 |
| 订阅热路径不被锁阻塞 | 翻译 + 调 FrameHandler 在读 loop 内同步跑(handler 自己保证 non-blocking) |

**Generation 跟踪**(解决 Subscribe-after-Connect 不发 open frame 的死锁):

```
connectAndServe:
  thisGen := h.currentGeneration.Add(1)   # 本次连接独占的代数
  for sub in h.sessions:
    if sub.generation == thisGen:
      continue                          # Subscribe 已经发了 open,跳过
    newID := mintStreamID("sess")
    sub.streamID = newID
    sub.generation = thisGen
    open{streamId:newID, endpoint:"session/follow", payload:...} → writeCh

Subscribe(sessionID, _):
  sub := {streamID:mint("sess"), generation:currentGeneration.Load()}
  h.sessions[sessionID] = sub
  h.byStreamID[sub.streamID] = sub
  if h.conn != nil && !h.closed:
    writeCh <- open{streamId:sub.streamID, ...}   # 立即发
  # 立即发的 sub.generation == thisGen
  # 下次 reconnect 时 toReopen 跳过它(避免 duplicate streamId → 1008 close)
```

**为什么需要这个**: 旧实现是 `connectAndServe` 单点建 `toReopen` 列表,Subscribe 不发任何东西。如果 `Start` 先连上 WS,再 `Subscribe(sid)`,这个 sid 永远进不了 `toReopen`,dsh 端从不知道 nightme 想要这个 session 的事件。修法: Subscribe 在 hub 已连接时立即发,sub 用 generation 标记自己"已发",reconnect 时不再 mint 新 streamId。

**dispatchWG 不再是 WaitGroup**: `sync.WaitGroup.Add(1)` 在并发 dispatch 热路径 + `Close` 的 `Wait()` 有 race(Go 文档: "Add(1) when counter is 0 must happen-before Wait")。`markDispatchStart` / `markDispatchDone` / `waitDispatchDrain` 改用 `sync.Mutex + counter + sync.Cond`:

```
markDispatchStart:  cond := sync.NewCond(&mu); count++
markDispatchDone:   count--; if count == 0: cond.Broadcast()
waitDispatchDrain: for count > 0: cond.Wait()
```

`cond.Locker` 由 `Cond.init` 时懒初始化,保持 struct literal 可读。

### 4.4 翻译层(`host/stream.go::translate*` + `handle_mux.go::handleMuxFrame`)

`session/follow` item 的 wire 形状 (`SessionFollowFrame`) 与 bridge 内部的 `{method, rpcID, payload}` envelope **不一样**。翻译层在 `StreamHub.dispatch` 完成:

| 物理 WS item.value | envelope `{method, rpcID, payload}` |
|--------------------|--------------------------------------|
| `{type:"snapshot", header, cursor, records, ...}` | `method="session/snapshot", payload=<raw snapshot>` → `handleMuxFrame::replaySnapshot` 解 records,逐个走 `dispatchEvent` |
| `{type:"event", event:{type, seq, time, data, ...}}` | `method=event.type`,`rpcID="seq-N"`,`payload=event.data + sessionId` |

`Router.DispatchMux(method, rpcID, payload)` 按 `payload.sessionId` 分派到 per-session handler → `handleMuxFrame(method, rpcID, payload)`。

`handleMuxFrame` switch:

- `session/snapshot` → `replaySnapshot` 解 records 逐个 `dispatchEvent` + `bumpLastSeq(cursor)`
- `session/subscribed` / `session/projection` → 已废,本版无 dsh 会发这些
- `approval/requested` / `approval/resolved` / `question/requested` / `question/resolved` → dsh 0.1.2-rc.1 不再发;若到则落进 default 分支(`recordAndCountUnknown` + warn `"dsh: mux unknown method"`),不 panic、不开 permission。真正的 respondable gate 在 host waterfall,见 §3.8。
- `assistant/chunk` / `turn/start` / `step/end` / `user/message` 等新 wire method → `isSessionEventType` 白名单 → 构造 `sessionEventEnvelope{Type:method, Seq:parseSeqFromRPCID(rpcID), Data:payload}` → `dispatchEvent` → `dispatcher.dispatch` → registry handler
- `host/cancel` → log
- 其它 → `recordAndCountUnknown` + warn log

`dispatcher.dispatch` 在 `eventRegistry` 里查 `env.Type` 命中即调 `handleAssistantChunk` / `handleAssistantMessage` / `handleTurnStart` / `handleTurnEnd` / `handleTodoWrite` 等,miss 走 `unknownCount++`。

`$events` item 的翻译在 `translateHostEvent`:

| 物理 item.value | envelope |
|------------------|----------|
| `{type:"emit", event, args:[...]}` | `method=event, rpcID=""`,payload=`{args:[...]}` |
| `{type:"waterfall", event, eventId, agentId, request}` | `method=event, rpcID=eventId`,payload=`{agentId, request}` |
| `{type:"cancel", eventId}` | `method="host/cancel", rpcID=eventId` |
| `{type:"ready", clientId, host:{home}}` | dispatch 在 host-stream item 路径捕获 `clientId`(`host.SetHostClientID`)+ log |

### 4.5 Router / Dispatch

`host/router.go::Router` 维护 `muxSubs map[sessionID]MuxFrameHandler`、`cwdBySess map[sessionID]string`(respawn 恢复用)、`hostHandler HostFrameHandler`、以及单张 `pending map["<sessionID>:<frameRpcID>"]chan string`(per-session 答案回环通道,`chan string` 非 typed decision)。per-driver 的多 pending 状态(`pendingApprovals` / `pendingQuestions` / `pendingOrder` / `lastApprovalID`)在 driver 里(`session.go`),不在 Router。

`Router.Snapshot()` 返回的 `Subscription` 带 `Handler` 字段,供 `tryRespawn` 跨 respawn 把 handler 灌进新 `Router`(`host/lifecycle.go::tryRespawn` 在 `oldCli.Close()` 之前调,见 §5.4)。`Router.EnumerateSubscriptions` 故意不暴露 `Handler` — 防止 `RecoverSubscriptions` 这类 caller 误把 handler closure 当值复制走,handler 闭包要的是*同 Client 路由表*里的同一份引用,不能跨 Client。

`DispatchMux(method, rpcID, payload)`:

1. `extractSessionID(payload)` → sessionID
2. `muxSubs[sessionID]` 命中 → `handler(method, rpcID, payload)`
3. miss → drop + `recordAndCountUnknown`

`handler` 是 `handle_mux.go::handleMuxFrame` 的方法值,继续走 dispatcher / approval / question 等分支。

approval 答案回环:driver 的 `pendingApprovals[frameRpcID] <- decision`;回复恒走 `RPCClient.SendWaterfallResult` 发 `/api/$events/result`(typed RPC envelope,`payload.eventId` = waterfall 的 `eventId`,`payload.clientId` 来自 `$events` 首帧 ready),见 §3.7。`approvalId` 是 audit-only,不是 answer key。

**Host waterfall demux**:host `$events` 上的 waterfall(`approval/request`、`user-questions/request`)在 frame 顶层带 `agentId`(`request.agent` 在 wire 上已被 `projectRemoteEventRequest` 剥掉,见 §3.8)。`host_waterfall.go` 用包级 `hostWaterfallBySess map[sessionID]*driver` 维护 demux 表;`installHostHandler` 由 `init()` 注册进 `host.SetLifecycleInstall`,在 Client 构造时(`spawnAndWire` / `tryAttachExistingDSH` 调 `host.OnLifecycleInstall(cli)`,先于 `cli.Start`)一次性装全局 `cli.SetHostHandler(hostWaterfallHandler)`,后续 driver 只 register 自己;`registerDriverForWaterfall(d)` / `unregisterDriverForWaterfall(d)` 在 `newDriver` / `Reset` / `Close` 钩子上调。`hostWaterfallHandler` 按 frame 顶层 `agentId` 查表 → `driver.handleHostFrame`,后者把 waterfall envelope 转成 mux envelope 形状调用现有的 `handleApprovalRequested` / `handleQuestionRequested`,reply key 仍是 waterfall 的 `eventId`(`/api/$events/result` envelope 不变)。

---

## 5. lifecycle

### 5.1 一次性 spawn(daemon 启动)

```
EnsureSharedHost(cfg) (host/ensure.go)
  ↓ 一次性
StartSharedHost:
  1. findFreePort(3080, 3081..3099)         # 端口策略
  2. proc.New("dsh", "--profile", "web", "--port", P)
  3. cmd.Start
  4. drainStdout goroutine:
       parse "dsh web: http://.../?token=..." → token
       send to launchURLCh (buffered, non-blocking)
  5. waitForListen(ctx, P)                  # TCP-poll 50ms
  6. mintAuthCookie(baseURL, token)         # GET /?token=... → 303 + cookie
  7. jar → NewRPCClientWithHTTP
         → NewStreamHubWithJar
  8. hub.Start(ctx)                         # 起 mux pump
  9. return &SharedHost{cmd, RPC, Hub, Router, ...}
```

### 5.2 一次 session(Start 长生命周期)

```
client.Subscribe(sessionID, cwd, handler)         # 走 cli.Subscribe = Router.Subscribe + Hub.Subscribe
  ↓
Hub.Subscribe:
  mint streamId, generation = current
  if h.conn != nil && !closed: writeCh <- open{...}   # 立即发
  else: 等 connectAndServe 的 toReopen 兜底
  return unsubscribe()

client.SessionCreate(cwd) / SessionPrompt(...)
  ↓
RPCClient.Post → /api/session/prompt {args: {request: {requestId, sessionId, mode, content}}}

WS 帧回流:
  session/follow item.value
    → translateSessionEvent
    → (method=event.type, rpcID="seq-N", payload=event.data+sessionId)
    → Router.DispatchMux
    → handleMuxFrame
    → dispatchEvent → dispatcher.dispatch → handler (handleAssistantChunk / handleTurnStart / ...)
    → driver.deliver → session.Events chan → runtime.pumpOutbound → OutboundMessage → channel.Send

agent.Close():
  1. Router.Unsubscribe(sessionID)
  2. session.cancel (best-effort)
  3. workspace.archiveSession (★ 隐藏 row;workspace 保留跨 session)
  4. close(events chan); wait lifecycle
```

### 5.3 一次性 RunOnce / Review

```
RunOnce := Start(cfg) + SendBlocks + drain → RunResult + defer a.Close()
Review  := RunOnce(prompt=agent.StandardPrompt())
```

`defer a.Close()` 触发 R4 隐藏 session row — `workspace.archiveSession(sessionID)` 是关键,见 §4.5。

**为什么用 archiveSession 不用 workspace.delete**: workspace 是 repo-scoped(`git rev-parse --show-toplevel`),跨 driver 共享 — 同一个 git repo 的 chat session 与 `/review` run 共用 workspace;删掉会牵连其他 active session。`archiveSession` 只隐藏 session row,workspace 持久。

### 5.4 重启 / 崩溃恢复 — 永久重试循环

**当前契约**:没有重试上限。`runMonitor`(`host/lifecycle.go`)单一 goroutine 永久循环,dsh 不论怎么死都重新拉起来。理由写在 `runMonitor` 的 doc comment 里:nightme 把 dsh host lifecycle 接管到端到端,transient failure(pnpm 更新 dsh shim、端口被短暂占用、...)不应该让 user 跑 `make restart`。

形态分两段,共享同一个 monitor goroutine:

```
runMonitor(h):
  defer close(h.watchdogDone)

  // health probe 跟 monitor 并行跑:每 healthProbeInterval 打一次 /api/session.list,
  // strikesMax 次连续失败调 forceKillCmd 发 SIGKILL,绕开 dsh 进程存活但内部事件循环卡死的盲区
  h.probe = NewHealthProbe(getClient, forceKillCmd, log)
  h.probe.Start()
  defer h.probe.Stop()

  for {
    select { case <-h.closed: return; default: }
    cmd := h.cmd
    if cmd == nil {
      // attached mode: 探 dsh,死了就 fallback spawn 一个 owned
      if monitorAttachedLoop() { return }    // 返回 true = shutting down
      cmd = h.cmd                            // fallback 完 re-read
      if cmd == nil { return }               // Spawner test hook 返回 nil
      continue
    }
    // owned mode: 阻塞在 cmd.Wait,死了就 respawn
    monitorOwnedLoop(cmd)
  }
```

两条支线共用的不变量:

- **forever retry**: monitorAttachedLoop 和 monitorOwnedLoop 都不返回错误,失败就按 `respawnDelay(attempt)` 退避后继续 — backoff 起点 `respawnBackoffBase = 500ms`,指数翻倍,撞 `respawnBackoffMax = 30s` 后保持 30s。所以「永久」实际是「最多等 30s + 重试一次」的速度,不是真的零延迟 spin。
- **port 复用**:respawn 沿用 `h.opts.Port`,不再走 `findFreePort`,避免每次失败 → 3081 → 失败 → 3082 漂移成「端口扫满也找不到空闲」的雪崩(原 finding 6)。
- **`ReplaceGlobal(cli)`**:每次成功 respawn 后替换 process-wide `*Client`,所以 `host.GetGlobal()` 永远返回最新可用的 client;旧的 `oldCli.Close()` 在 background goroutine 跑,新 client 订阅不会跟它阻塞竞争。
- **Router + Hub 同步重订**:`tryRespawn` 在替换 client 之前先 `oldCli.Router.Snapshot()`,把 Handler 灌到新 `cli.Router`,再调 `Client.RecoverSubscriptions` 重新 `Hub.Subscribe`(`$events` ready frame 还没来时 Subscribe 是 no-op,WS 起来后 `toReopen` 会 reopen 这些流)。详见 §13.3。

attached → owned 升级:monitorAttachedLoop 检测到 attach 失败(`defaultAttachedProbeStrikes` 次连续 ping 失败),调 `spawnAttachedOnce` 跑一次 fallback spawn(`spawnOnce` + cookie mint + `WaitForDSHReady`)。成功后填 `h.cmd`、切到 owned mode 继续循环 — monitor 同一 goroutine,只是下一轮 `cmd != nil` 走 owned 分支。

post-respawn recovery(`tryRespawn` 的结尾):

```
  for each active sub in oldCli.Router.Snapshot():
    if sub.Handler != nil:
      cli.Router.Subscribe(sub.SessionID, sub.CWD, sub.Handler)
  ReplaceGlobal(cli)
  if oldCli != nil:
    go oldCli.Close()                  // background: 不能阻塞 monitor
  Client.RecoverSubscriptions:         // Hub 侧重订 + rpcId 复用
    for each sub in Router.EnumerateSubscriptions():
      RPC.SessionCreate(sessionId, cwd) → 验 server-side session 还在
      Hub.Subscribe(sessionID, wrapper)  // mux 流重 open
```

respawn 循环的 caller-side 镜像在 §4.2.1 — `PostWithReconnect` 用同样的 `respawnDelay` 曲线,在 host 处于 respawn 窗口的 31.5s 内吃掉 transport 瞬态错误,跟 watchdog 同步。

---

## 6. 关键设计决策

### 6.1 为什么单独 `host/` 子包,不分到 `internal/bridge/dsh/`

shared host 是**多 session 共享**的,任何 ChatSession / AgentSession 都从 `host.GetGlobal()` 拿同一个 `*Client`。`host/` 把"全局 dsh 进程 + RPC + WS + Router"封装成单例,`dsh/` 只管"单 session 生命周期 + 翻译层 + 与 agent 包的接口"。Phase 3 之前共存,Phase 3 时把 envelope 类型 / 翻译层 / `handle_mux.go::handleMuxFrame` 合并到 `host/` 后再删 `dsh/`。

### 6.2 nightme 为什么能 attach 用户自启的 dsh

dsh 0.1.2-rc.1 的 `@deepseek-ai/dsh-client-connection/lib/index.js::BrowserAuth` 用 `client-connection/browser-session.secret` 签 dsh-auth cookie。这个 secret 持久化在 `~/.dsh/.credentials.yaml`,**所有共享同一个 `~/.dsh/` 目录的 dsh 都加载同一份 secret**。

nightme 直接读 secret + 签出 cookie,**跳过 launch token exchange 直接 attach**。`host/lifecycle.go::tryAttachExistingDSH` 走这个路径:

1. mint cookie from `~/.dsh/.credentials.yaml` 的 secret
2. POST `/api/session/list` 用 minted cookie 验证
3. 200 OK → attach(ownsProcess=false,不 kill 用户 dsh)
4. 3080 不可达或 cookie 拒绝 → `reclaimPort(3080)` + spawn 自己 dsh(独立 secret,独立 session 历史)

**效果**:daemon 重启不再丢失 session 历史,也不再有"daemon 在 3081+ 留一堆孤儿 dsh"的 sprawl 模式。

### 6.3 为什么有 `host/stream.go::translateSessionEvent` 翻译层

物理 WS item 是 `SessionFollowFrame`(有 `type:event|snapshot` 二态),bridge 内部 envelope 是 `{method, rpcID, payload}`(Router 按 method 路由、handler 按 method 分支)。两者**不**是一回事。翻译层把 wire 上的 event.type 拆出来当 method,event.data 当 payload,event.seq 当 rpcID。这样:

- `handle_mux.go` switch 用业务概念 method (`assistant/chunk` / `turn/start` / `step/end`),与 dsh 早期 wire(`session/event` envelope 套 envelope)解耦
- `Router.DispatchMux` 不用关心 wire 细节,只按 `{method, rpcID, payload}` 路由
- `dispatcher.dispatch` 的 registry 按 env.Type 查 handler,与 wire 形状解耦

代价:每次 wire 大改要重写翻译层 + 测试 fixture。但 wire 改的频率远低于 bridge 逻辑改的频率,值。

### 6.4 为什么 `host/client.go` 自己做 `methodDotsToSlashes` 和 `wrapArgs`

caller 不必记:
- method 名用 SLASH 还是 DOT
- payload 要不要包 `args`
- `session.list` wrapper 是 `request` 还是 `_request`
- `commands/execute` 是 typed(`request:`)还是 flat-arg

`RPCClient.Post` 集中这些 wire 细节。如果 dsh 后续再改 wire,只动 `host/client.go` + `host/stream.go` 两个文件,caller 0 修改。

### 6.5 `dispatchWG` 不再用 `sync.WaitGroup`

Go 文档原文: "Note that calls with a positive delta that occur when the counter is zero must happen before a Wait." 我们的热路径 (`dispatch` 在 `readLoop` 里) 调 `Add(1)`,Close 调 `Wait()`,跨 goroutine + 没 happens-before 边 → race detector 偶尔会抓到 "Wait returned before Add(1)"。改用 `sync.Mutex + counter + sync.Cond`,所有 Add/Done/Wait 都过同一把锁,counter 是单一真相。代价:多一次 mutex acquire(单帧 ns 级 vs WS 帧 ms 级,忽略)。

### 6.6 generation 跟踪

§4.3 详细论证。核心:让 `Subscribe` 在 hub 已连接时立即发 open 帧,但用 `sub.generation == currentGeneration` 标记,让 `connectAndServe.toReopen` 跳过(否则会 mint 新 streamId + 重复 open → server 1008 close)。hub 重连时 `currentGeneration.Add(1)`,老 sub 的 `sub.generation < currentGeneration` 才重 mint,新的跳过。

### 6.7 `request/header` 等新 event.type 不在 dispatcher registry 里

discoverer 策略是 `recordAndCountUnknown` 计数 + warn log,而不是 fail-fast。好处: dsh 加新 event type 不会让 nightme 崩溃(graceful degradation),ops 通过 `DumpWireStats` 看 unknown count 决定是否升级 bridge。坏处: 新事件被无声丢弃,直到有人升级 dispatcher。trade-off 选前者(用户实机验证发现 `request/header` 是新增的,dump 可见,补 handler 是 PR 级别的工作)。

### 6.8 WS Pong handler + 客户端心跳(2026-09-13 实测修正,review 二次修正)

dsh server 端 `RemoteStreamMuxServer` 在第一笔 upgrade 后启动 `setInterval(ping, 2000)`,`MAX_MISSED_HEARTBEATS=2`(4s 没收 pong → `socket.terminate()`,client 看到 close 1006 abnormal closure,无 close frame)。bridge 当前用 gorilla `websocket.NewClient` 默认配置,**没有装 PingHandler** → 每条 WS 4s 内必断,然后 backoff 重连,8s 后又断,自激循环。

修法(`host/stream.go::connectAndServe`):

```go
// 1. 在 PingHandler 里同时刷新 read deadline —— gorilla
//    把 ping/pong/close 等控制帧直接 dispatch 到 handler,
//    ReadMessage 不会返回,所以仅在 readLoop 重置 deadline
//    是不够的:idle session(只有 2s ping,没有业务帧)60s 后
//    会因 deadline 过期被踢。Reset on every ping 让 deadline
//    永远对齐"最后一次网络活动"。
conn.SetPingHandler(func(appData string) error {
    _ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
    return conn.WriteControl(websocket.PongMessage,
        []byte(appData),
        time.Now().Add(time.Second))
})

// 2. 初始 deadline(retry 1: connect-and-idle 阶段)。
_ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))

// 3. readLoop 每帧 reset(retry 2: 业务帧数据通路)。
for {
    _, msg, err := conn.ReadMessage()
    _ = conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
    ...
}
```

`wsReadDeadline` 60s,远大于 dsh 的 2s ping 间隔 — 只在 dsh 整个 60s 没动静时才触发(那时 reconnect 比 hang 好)。

**测试**:`host_test.go::TestStreamHub_PingHandlerResetsReadDeadline` —— 验证 idle 200ms 后 mux 连接仍保持(没有 reconnect)。如果未来 review 又把 deadline reset 退回到只在 readLoop 改,这个测试能立刻发现。

副作用:这条 ws 永远不会因为"server 长时间不发帧"而死。配合 §13.3 + §14.5 respawn Router + Hub 同步重订,`/review` 实际能跑通。

### 6.9 为什么 caller-side 重试坐在 RPC 层(`PostWithReconnect`)

`§5.4` 的 watchdog 永久 retry 是 host-side;`§4.2.1` 的 `PostWithReconnect` 是 RPC-side。两边用同一条 `respawnDelay` 曲线 — `caller 等待 N 秒` 与 `host 下次 respawn 尝试` 时间一致,所以第一条 caller retry 命中刚拉起来的新 dsh。

为什么不放在 `Post` 自己里而是单开 `PostWithReconnect`:

- **`WaitForDSHReady`(`client.go`)自己已经是 retry loop**。如果 `Post` 内置 retry,`WaitForDSHReady` 调用时嵌套一层,worst-case backoff × attempts 叠加。
- **业务错误不该被重试掩盖**。`Result.Error`(gateway/input-invalid、bad-request、session-conflict 等)是 server 主动拒绝,重试只会再错一次;HTTP 5xx / decode / rpcId mismatch 是 wire 异常也不是 transport 问题。这些在 `isTransientTransportError` 都是 false,直接返回。
- **长尾 raw `Post`(`session.prompt` / `session.history` / `session.list` / `session.modelCatalog`)走稳态**,host 已经活着的概率远大于 respawn 窗口的瞬态概率,加 retry 没收益反增延迟。这些调用继续走 `Post`。per-session 的 model 解析走 `session/control` 流的 `modelSelection` projection,不走 RPC — 见 §3.4a。

幂等性边界(必须知道,因为这是 caller-visible 差异):

| Endpoint | 类别 | server-side 幂等? | retry 安全? |
|---|---|---|---|
| `workspace.create` | 写 | 是(按 path dedupe,重复调返回同一 workspaceId,`created:false`) | 安全 |
| `session.create` | 写 | 否(server 按调用序 commit,transport 失败但 server 已 commit 时重试会开第二个 session,旧 sessionId 丢失,产生孤儿 row) | 产生孤儿;严格 caller 应预分配 `opts.SessionID` |
| `session.prompt` | 写 | 是(server-side idempotent on `requestId`,client-mint) | 安全(同 requestId 不会落两次) |
| `session.history` / `session.list` / `session.modelCatalog` | 读 | n/a(读不写,结果可重复) | 安全 |
| `workspace.archiveSession` / `workspace.delete` | 写 | 是 | 安全 |

---

## 7. Operational lessons(实机 dsh 0.1.2-rc.1 接入经验,2026-09-11)

本节按"踩坑 → 根因 → 修复"格式记录,方便下次接入时直接复用。

### 7.1 dsh-auth cookie 是 HMAC-SHA256,不是 JWT

**踩坑**:早期假设 dsh-auth 走 launch token exchange(GET `/?token=...` 拿 303 + Set-Cookie),以为 cookie 是不可伪造的 — 所以 nightme 不能 attach 到用户自启的 dsh。

**实测推翻**:`@deepseek-ai/dsh-client-connection/lib/index.js` 的 `encodeCookie`:

```js
cookieName(authority) = "dsh-auth-" + base64url(sha256(authority))
cookieValue = "v1." + base64url(JSON payload) + "." + base64url(HMAC-SHA256(secret, body))
payload = {version:1, authority:"<host:port>", issuedAt:<ms>, expiresAt:<ms>}
```

secret 持久化在 `~/.dsh/.credentials.yaml` 的 `client-connection/browser-session.payload.secret`(32 字节,**URL-safe base64 不带 padding**)。所有共享这个 `~/.dsh/` 目录的 dsh 进程都加载同一份 secret。

**byte-for-byte 验证**(`TestMintDSHAuthCookieFromCredentials_MatchesRealCookie`):用 2026-09-11 实机 dsh 0.1.2-rc.1 在 `:3088` 捕获的真实 cookie 做 fixture,自己写 HMAC 重新签名,产出**完全一致**的 cookie。

**生产代码**:`host/lifecycle.go::mintDSHAuthCookieFromCredentials` + `loadBrowserSessionSecret` 用 `gopkg.in/yaml.v3` 解析 `.credentials.yaml`,按上面的算法签名。错误情形(secret 不在 / 文件不可读 / YAML 损坏)会 fail loud,不静默 fallback。

### 7.2 tryAttachExistingDSH 比 spawn 优先级高

**踩坑**:早期 `StartSharedHost` 看到 3080 被占就直接 fallback 到 3081,造成"daemon 重启一次就 spawn 一个新 dsh"的 sprawl,长期下来 3080-3099 散落 4-5 个 dsh 进程。

**修复**:`host/lifecycle.go::tryAttachExistingDSH` 用 mint 的 cookie 验证 3080 可用 → 试 3081-3099 → 都失败才 spawn:

```go
port := defaultDSHPort  // 3080
if attached, h := tryAttachExistingDSH(ctx, logger); attached {
    return h, nil  // 复用用户的 dsh
}
// 才 fallback
```

**注意**:`attachedSharedHost.ownsProcess=false`,watchdog 不能 kill 它。如果用户的 dsh 死了,nightme daemon 不知道 → 下次 `/new` 时再次 attach,会 retry;如果还是失败,fallback spawn。

### 7.3 `cli.Start(ctx)` 必须用长生命周期 ctx,不能复用探测 ctx

**踩坑**(2026-09-11 实测):`tryAttachExistingDSH` 里用 `probeCtx` (10s timeout) 调用 `cli.Start(probeCtx)`。attach 成功后,Hub 的 WS pump 收到 10s 超时 → exit → session events 停止回。

**修复**(`lifecycle.go`):`cli.Start(ctx)` 用 `ctx`(StartSharedHost 的 caller ctx,daemon lifetime),**不用** `probeCtx`。`probeCtx` 只给 cookie 探测用,attach 成功后立刻 cancel。

```go
// WRONG:
if err := cli.Start(probeCtx); err != nil { ... }
// RIGHT:
if err := cli.Start(ctx); err != nil { ... }  // caller ctx, lifetime = daemon
```

**症状模式**:session events 停止回 + attach 之后看不到 `mux stream connected`(deferred open 没 fire)→ 怀疑 Hub pump 已死。

### 7.4 `session.list` 是 POST + slash,不是 GET + dot

**踩坑**:`TestTryAttachExistingDSH_ReusesRunningDSH` 第一版用 `client.Get(baseURL + "/api/session/list")` → **HTTP 404**。以为是 cookie 没签对,debug 了半天。

**根因**:`@deepseek-ai/dsh-api-session-controller/lib/typert.host.js` 把 `session.list` 标成 typed POST + args wrapper(`{_request:{}}`)。method 在 envelope 里是 `session/list`(slash),URL path 也是 `/api/session/list`。

**修复**:`attach probe` 用 `http.NewRequest("POST", baseURL+"/api/session/list", body)`,envelope 是 `{"type":"client-request", "method":"session/list", "payload":{"args":{"_request":{}}}}`。

这条经验也适用于所有 typed methods:`session.create`、`session.cancel`、`workspace.list`、`workspace.create` —— **全是 POST + envelope**。只有少数 fire-and-forget 的(`commands/execute`)可能走其他 shape。

### 7.5 dsh 3080 fallback 3081 才是设计错误

**踩坑**(长期):用户多个 worktree 各跑一个 nightme daemon + dsh。`fix-dsh-spawn` worktree 的 daemon 启动后 dsh 占 3080;`fix-dsh-ask-question` 的 daemon 启动,看到 3080 被占,fallback 3081 spawn 自己的 dsh。几次 `/new` 后,3080-3083 全被占用,用户切 worktree 找不到能 resume 的 dsh。

**修复**:本节 §7.2 描述的 tryAttachExistingDSH → 一个 fix 解决了"daemon 重启丢 session"和"orphan dsh sprawl"两个问题。

**遗留**:`session.list` 路径 404 那条 — 没在生产代码上修,只修了测试代码。生产代码用 `RPCClient.SessionList`(Post),应该没问题,但 `tryAttachExistingDSH` 用的 raw `client.Do` 路径要小心(目前已用 POST,以后改 typed method 时记得同步)。

### 7.6 daemon.log 里的 attach 成功信号

attach 路径触发后,`host/stream.go::connectAndServe` 跟 `dispatch` 会产出这些行(顺序):

```
INFO dsh.host: mux stream connected url=ws://127.0.0.1:<port>/api/remote.mux reopen_count=...
INFO dsh.host: mux ready client_id=<uuid> host=...
```

`dsh.host: mux ready` 带 `client_id` 是关键 —— 它意味着 `$events` 首帧 `ready` 已被 `host/stream.go::dispatch` 的 host-stream item 路径捕获并写入 `host/host_state.go::SetHostClientID`,`SendPermission` 的 `/api/$events/result` 才有 `clientId` 可填。

`ready` 帧**不**走 `hostWaterfallHandler`(`host_waterfall.go` 的 handler 只处理 `emit` / `waterfall` / `cancel`,`ready` 在 dispatch 站点直接 `SetHostClientID + invokeOnHost("ready", ...)` 就 return)。所以 attach 成功的稳态日志就是上面两行,没有 `hostWaterfallHandler invoked` 行。如果只看到 `mux stream connected` 却没有 `mux ready`,说明 WS 握手通了但 `$events` 流没被服务端推送 —— 通常 dsh 内部 plugin 未就绪或 cookie 被拒。`installHostHandler` 本身不打日志(幂等,装在 `host.OnLifecycleInstall` 钩子里);要看它是否注册过,看 `host_waterfall.go::init` 是否执行(import 链)。

### 7.7 多 worktree 共享 ~/.dsh/.credentials.yaml

**潜在问题**:用户有几个 nightme worktree 都 import `internal/bridge/dsh`,它们的 `~/.dsh/.credentials.yaml` 是同一个文件。如果一个 daemon 用 secret A 创了一个 session,另一个 daemon 看到 secret A 也对,但 cookie 在 dsh 看来是用 secret A 签的 — **能 validate 吗?** 能,因为 dsh 自己也是用 secret A 签的。

**风险**:如果用户 `rm ~/.dsh/.credentials.yaml`(误操作),所有旧 dsh 实例会变得不响应 cookie 验证 → 新 daemon 会一直 fallback spawn。建议**永远不删除这个文件**,且 `~/.dsh/` 目录 mode 0700。

---

## 8. 测试金字塔

### 7.1 mock(无需真 dsh)

| 文件 | 锁 |
|------|------|
| `host/host_test.go` | StreamHub + Router + Subscribe + connectAndServe mock WS,5 个 TestClient_* |
| `session_test.go` | dispatcher + translator 状态机 |
| `dispatch_test.go` | 11 种 event.type handler fixture |
| `permissions_test.go` | approval 流 + 5min timeout |
| `handle_mux_test.go` | 新 wire method 路由 |

### 7.2 真 dsh e2e(门控 tag)

```
NIGHTME_TEST_DSH_URL='http://127.0.0.1:3082/?token=...' \
  go test -tags wire_e2e -run TestWireE2E -v ./internal/bridge/dsh/host/
```

| 测试 | 锁 |
|------|------|
| `TestWireE2E/workspace/create` | workspace.create wire |
| `TestWireE2E/session/create` | session.create wire |
| `TestWireE2E/session/prompt` | session.prompt + requestId |
| `TestWireE2E/session/list` | session.list + _request wrapper |
| `TestWireE2E/commands/execute` | flat-arg commands |
| `TestWireE2E/session/cancel` | session.cancel |
| `TestWireE2E/workspace/archiveSession` | archiveSession |
| `TestWireE2E/workspace/delete` | delete |

| 测试 | 锁 |
|------|------|
| `TestWireWS_E2E`(`wire_ws_e2e_test.go`) | 整条 WS 链路: auth mint → /api/remote.mux connect → Subscribe(generation 跟踪) → session.prompt → 收 `assistant/chunk` 流 + `assistant/message` + `turn/end`。验证 translateSessionEvent / translateHostEvent 的 wire 形状在真 dsh 上正确分发。 |

### 7.3 手工验证(本机真 dsh + 浏览器 dashboard)

```
1. bin/nightme _daemon  → spawn dsh on 3080
2. dsh --profile web --no-open --port 3081  → 另起一份做对照
3. 浏览器开 http://127.0.0.1:3080 → 跟 dashboard 一样的 session 跑一遍
4. grep "dsh: mux ready\|mux read\|mux dispatch\|EventAgentText\|turn/end" bin/nightme logs
5. 期望: 两边 UI 与 nightme event 流完全对齐
```

---

## 9. 与其他 bridges 对照

| 维度 | claude | codex | pi | opencode | **dsh** |
|------|--------|-------|----|----|---------|
| Transport | stream-json stdio | JSON-RPC stdio | JSONL RPC stdio | HTTP + SSE | **HTTP + WS(shared host)** |
| Spawn | `claude -p`(RunOnce)/ stream-json(Start) | `codex exec`(RunOnce)/ app-server(Start) | `pi --mode json -p`(RunOnce)/ RPC(Start) | `opencode run`(RunOnce)/ `opencode acp`(Start) | **`dsh --profile web`(统一)** |
| 长生命周期 | ✅ | ✅ | ✅ | ✅ | **✅(同一进程,RunOnce 用临时 sessionId)** |
| 接收事件 | stdout stream-json | JSON-RPC notifications | JSONL RPC events | SSE | **WebSocket mux demux** |
| Approval | JSON-RPC request | JSON-RPC server request | (MVP auto cancel) | HTTP RPC | **HTTP POST `/api/$events/result`** |
| 多模态 | ✅ stream-json content array | ✅ `-i` flag | ✅ `prompt.images` | ✅ attachments | ✅ text + image inline |
| 跨进程 resume | ✅ `--resume` | ✅ `thread/resume` | ✅ `--session-id` | ✅ sessionId | ✅ `session.fork` + `session.list` |
| 二进制自包含 | ❌ npm | ❌ npm | ❌ npm | ❌ npm | ✅ npm |
| RunOnce 隔离 | `claude -p` 新进程 | `codex exec` 新进程 | `pi -p` 新进程 | `opencode run` 新进程 | **`session.create` 新 sessionId,共用 dsh web 进程** |
| RunOnce 收尾隐藏 session | N/A(进程退即清) | N/A | N/A | N/A | **`defer a.Close()` → `workspace.archiveSession`** |

---

## 10. 不在范围(deferred)

| 项 | 理由 |
|----|------|
| `dsh --profile headless` JSON-RPC bridge | 见 dsh-api 早期讨论,headless 不发结构化事件,无 `--resume`,跨 session 上下文泄漏风险。统一走 web |
| `dsh-jsonrpc-agent-pkg` Python wheel | PyPI 是 1.5KB placeholder,真 binary 在仓内 `python/sdk-runtime/`,`pnpm run build-exe` 才能出。nightme 拒绝自建 dsh 二进制(违反 "不修改 agent 本地默认配置" 原则) |
| dsh 早期 wire(`session/event` envelope 套 envelope) | 0.1.2-rc.1 已废,翻译层已迁到新 wire 形状 |
| dsh 早期 mux 协议(`/api/events.mux` + `/api/events.host` 双 WS) | 同上,合并到 `/api/remote.mux` |
| 批量 session 端(`session.list` 之外的分页 API) | 当前 `session.list` 已满足 resume picker 需求;分页用 `cursor` 字段,无 wire 改动 |
| dsh image 端 | dsh 0.1.2-rc.1 assistant baseline-only 不产图;要等 dsh 加 image capability |
| 跨平台 `dsh` install | 用户自己 `npm install -g @deepseek-ai/dsh`,不写进 nightme 安装流程 |
| request/header 等新 event.type dispatcher handler | `recordAndCountUnknown` 计数 + warn log,等 dsh 稳定后单独 PR 补 |

---

## 11. 排错速查

| 症状 | 根因 | 修法 |
|------|------|------|
| `dsh: not found in PATH` | `@deepseek-ai/dsh` npm 未装 | `npm install -g @deepseek-ai/dsh` |
| `no free port in range 3080-3099` | 3080-3099 全被占 | `lsof -nP -iTCP:3080-3099 -sTCP:LISTEN` 看谁,清掉或换 `findFreePort` 范围 |
| `dsh.host: dsh not listening on port N: timeout ...` | spawn 慢 / bind 失败 / 端口被抢 | 看 stderr(已附在 error + Warn 字段);`lsof -nP -iTCP:127.0.0.1:N -sTCP:LISTEN` |
| `dsh.host: POST session/prompt: HTTP 404` | URL path 错(用了 `/api/session.prompt` 而不是 `/api/session/prompt`) | 确认 `methodDotsToSlashes` 调用链未断 |
| `result.ok=false, error.code="bad-request"` | envelope 缺 `type` 或 `method` 字段;`requestId` 缺失;`mode` 非 queue/steer | 看 stderr 上的 dsh 错误详情 |
| `result.ok=false, error.code="gateway/arguments-invalid"` | typert 严格校验失败:字段缺失或多余 | 对照 dsh-api-gateway/lib/types/* 的 `*Schema` 与 `expected = new Set(parameters.map(p => p.wire))` |
| `result.ok=false, missing "_request"; unexpected "request"` | `session.list` wrapper key 写错 | 用 `_request` 而不是 `request`(`RPCClient.SessionList` 已处理) |
| `WS upgrade 400 Invalid Sec-WebSocket-Protocol` | bridge 设了自定义 `Sec-WebSocket-Protocol` | 确认 `host/stream.go::connectAndServe` 不设这个头 |
| `WS 1008 close, invalid Remote stream request` | open 帧多/少字段(typert exactKeys) | 对照 §3.3 open 帧 shape |
| **`ws dial ...: unexpected EOF`(每 4-8s 一次)**(2026-09-13 实测) | dsh server 端 `setInterval(ping, 2000)`,missed >= 2 次(4s 没收到 pong)→ `socket.terminate()`,client 看到 close 1006 abnormal closure | 装 pong handler:`conn.SetPingHandler(...)` 立即回 `PongMessage`;`readLoop` 加 `SetReadDeadline(60s)` + 每次 ReadMessage 后 reset,见 §6.8 |
| **`dsh.host: health probe failed err=... HTTP 404`**(2026-09-13 实测) | dsh 不暴露 `/health` 路由(0.1.5-rc.1 源码确认,只有 `/api/remote.mux` upgrade + `/api/*` RPC) | `host/health.go` 走 `cli.RPC.SessionList(ctx)` typed RPC(cookie auth + 判 `result.ok` 而不是 HTTP 状态),无 `healthProbePath` 字段 |
| **`POST /api/respond: HTTP 404`**(2026-09-13 实测) | approval / question 回复走 `/api/$events/result`(typed RPC),不是 `/api/respond` | `SendPermission` 恒走 `RPCClient.SendWaterfallResult(ctx, clientID, eventID, outcome)`(`$events/result` typed RPC),见 §3.7 |
| **`WARN dsh: mux unknown method method=system/message` 或 `request/header`**(2026-09-13 实测) | bridge `isSessionEventType` allow-list 没覆盖这两个 dsh event.type,它们出现在 turn 序列(seq=2-3)早于 assistant 帧 | 加到白名单(或显式 deny 不 warn);这本身不致命,但 seq=0/1 缺位会导致 `tr.active` 永不起,见 §3.5 + §6.7 |
| **`dsh.host: post-respawn recovery complete reattached=0 orphaned=0`** 但 `reattached` 应该 > 0(2026-09-13 实测) | `tryRespawn` 把 `oldCli.Close()` 放在 `ReplaceGlobal(cli)` 之后,旧 Client 的 `Router.muxSubs` / `cwdBySess` 永远不会被新 Client 的空 Router 读到;`RecoverSubscriptions` 走的是新 Router | 把 Router 提到 `SharedHost` 上跨 respawn 复用,或 `tryRespawn` 创建新 Client 后把 `oldCli.Router` 的 entries snapshot 灌进新 Client.Router |
| `dsh.host: item for unknown stream` | streamId 不在 `byStreamID` 里 | 通常是 reconnect 后 streamId 漂移;检查 `currentGeneration` 逻辑 |
| `dsh.host: session/archiveSession not found` | sessionId 已被归档或从未创建 | benign,通常来自 race |
| session 跑通但 `assistant/chunk` 不流 | 旧代码: dispatchWG race;新代码: 已修 | grep `dsh.host: dispatch handler panic\|mux unknown method` 找断点 |
| `dsh.host: WS cookie 401 Unauthorized` | jar 没注入 WS upgrade header | 确认 `connectAndServe` 用 `websocket.NewClient` + 手工塞 Cookie 头 |
| `panic: sync: negative WaitGroup counter` | 旧 dispatchWG race | 已修;若再现查 `markDispatchStart` / `markDispatchDone` 配对 |
| `Close()` 卡 30s | 服务端不响应 / cancel | SIGKILL 兜底(`driver.closeOnce` 模式) |
| 测试 hang | 走了代理 | `unset HTTP_PROXY HTTPS_PROXY ALL_PROXY http_proxy https_proxy all_proxy FTP_PROXY ftp_proxy` |
| dsh 默认端口漂移 | dsh 升级 | 改 `findFreePort(3080, 3099)` 起点或重新 `pnpm install -g @deepseek-ai/dsh@<pinned>` |

---

## 12. 参考

**官方源码**(GitHub `deepseek-ai/deepseek-harness`):

| 文档章节 | 源码路径(tag `dsh-v0.1.2-rc.1` / `dsh-v0.1.5-rc.1` 都成立,wire 没动) |
|---|---|
| §3.1 / §7.1 dsh-auth cookie HMAC-SHA256 + secret | `packages/client/connection/src/browser-auth.ts` |
| §3.2 / §3.6 typed RPC envelope + typert 严格校验 | `packages/client/connection/src/rpc-schema.ts`,`packages/client/connection/src/rpc.ts`,`packages/typert/` |
| §3.3 `/api/remote.mux` WS mux + 心跳 + 逻辑流 dispatch | `packages/api/gateway/src/stream-protocol.ts`,`packages/api/gateway/src/stream-server.ts`(`RemoteStreamMuxServer`),`packages/api/gateway/src/index.ts` |
| §3.4 $events stream + waterfall frame | `packages/api/gateway/src/stream-protocol.ts`(`RemoteEventDownlinkFrame` + `projectRemoteEventRequest`) |
| §3.5 session/follow stream items | `packages/session/`(`SessionEvent` types) |
| §3.7 waterfall result 回环 | `packages/api/gateway/src/stream-protocol.ts`(`REMOTE_EVENT_RESULT_ENDPOINT`,`parseRemoteEventResult`) |
| §3.8 host waterfall wire + `request.agent` strip | `packages/api/gateway/src/stream-protocol.ts::projectRemoteEventRequest` |
| §7.1 cookie signing | `packages/client/connection/src/browser-auth.ts::encodeCookie` |

**本机位置**(npm 全局安装的 dsh 0.1.5-rc.1,路径因 pnpm layout 不同):

```bash
# 找到 dsh 实际安装路径
realpath $(which dsh)
# 例如 /home/devin/.pnpm/global/5/.pnpm/@deepseek-ai+dsh@0.1.5-rc.1_*/node_modules/@deepseek-ai/dsh/
```

仓内源码在 dsh 安装路径下,直接读 `lib/*.js` (已经 bundle 过),要看 TS 源码 + 类型必须上 GitHub。

**手工 e2e 探针**:

- `internal/bridge/dsh/host/wire_ws_e2e_test.go`(`//go:build wire_e2e`,`NIGHTME_TEST_DSH_URL` 门控)— `go test -tags wire_e2e -run TestWireWS_E2E -v` 跑真 dsh 全流程,验 Subscribe-after-Connect 路径 + 翻译层在真 dsh 上行为
- `internal/bridge/dsh/host/wire_waterfall_e2e_test.go` — waterfall / approval / question 路径
- `internal/bridge/dsh/host/auth_mint_test.go` — cookie 签名 byte-for-byte 验证(§7.1 fixture)

**反向工程方法**:见 §0.4,核心是 `gh api repos/deepseek-ai/deepseek-harness/compare/<old>...<new>` 加 dashboard client (`packages/client/connection/src/`) 加 server (`packages/api/gateway/src/`) 三件套。

---

## 13. 修复方案(2026-09-13 实机验证产出)

把今天研究出来的 wire 漂移 + 实机测试结论落到代码改动。按改动大小 / 风险排:

### 13.1 P0 — WS Pong handler(`host/stream.go::connectAndServe`)

**根因**:dsh server 端 `RemoteStreamMuxServer.startHeartbeat()`(`stream-server.ts`)每 2s 发 Ping,`MAX_MISSED_HEARTBEATS=2`,missed ≥ 2 → `socket.terminate()`(无 close frame,client 看到 1006 abnormal closure)。bridge 当前用 gorilla `websocket.NewClient` 默认配置,没装 PingHandler。

**改动**:

```go
// host/stream.go::connectAndServe,after websocket.NewClient succeeds
conn.SetPingHandler(func(appData string) error {
    return conn.WriteControl(websocket.PongMessage,
        []byte(appData),
        time.Now().Add(time.Second))
})
// readLoop 加 read deadline,每帧 reset(避免 server 长时间不发帧时 hang)
const wsReadDeadline = 60 * time.Second
conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
// 之后 readLoop 每次 ReadMessage 成功后立刻 reset:
conn.SetReadDeadline(time.Now().Add(wsReadDeadline))
```

**测试**:改完跑 §7.3 `wire_ws_e2e_test.go`,加一段 30s 静默断言(不发任何业务帧)后 server 仍持有 WS。

**风险**:低 — gorilla 支持 PongMessage 跨多个 read goroutine;`SetReadDeadline` reset 不影响已有读。

### 13.2 P0 — health probe 改 `RPCClient.SessionList`(`host/health.go`)

**根因**:dsh 不挂 `/health`,返回 404(`stream-server.ts` + `index.ts` 都只 register upgrade route,无 GET 端点)。`healthProbePath = "/health"` 写死。

**改动**:

```go
// host/health.go
const (
    healthProbeInterval   = 30 * time.Second
    healthProbeTimeout    = 3 * time.Second
    healthProbeStrikesMax = 3
)

func (h *HealthProbe) tick() {
    cli := h.clientGetter()
    if cli == nil {
        h.recordFailure(fmt.Errorf("dsh.host: health probe: client is nil"))
        return
    }
    ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
    defer cancel()
    // 走 typed RPC:cookie jar 自动带,HTTP 401 vs HTTP 200 都不重要,只关心 result.ok
    resp, err := cli.RPC.SessionList(ctx)
    if err != nil {
        h.recordFailure(fmt.Errorf("dsh.host: health probe: %w", err))
        return
    }
    if !resp.Result.OK {
        h.recordFailure(fmt.Errorf("dsh.host: health probe: result.ok=false err=%s",
            resp.Result.ErrorMessage()))
        return
    }
    // success — reset strike count
    h.mu.Lock()
    if h.strikes > 0 {
        h.logger.Info("dsh.host: health probe recovered", "prior_strikes", h.strikes)
        h.strikes = 0
    }
    h.mu.Unlock()
}
```

不再需要 `healthProbePath` 字段;`http *http.Client` 也可以删掉(改用 cli.RPC 的 cookie jar + typed RPC)。

**测试**:`health_test.go` 现有 5 个 case 改 mock endpoint,从 `httptest.NewServer` 直返 404 改成 mock RPC server 返 `{result:{ok:true}}`。

**风险**:低 — `RPCClient.SessionList` 是已有的 typed RPC,失败模式不变。

### 13.3 P1 — respawn Router + Hub 移植(`host/lifecycle.go::tryRespawn` + `host/host.go::RecoverSubscriptions`)

**根因**(两层):

1. `tryRespawn` 创建新 Client(`New` 会调 `NewRouter(log)` 建空 Router)后 `ReplaceGlobal(cli)` + `oldCli.Close()`,新 Router 是空的;`RecoverSubscriptions` walk 新 Router → 永远 `reattached:0`。
2. **review-driven gap**(2026-09-13):即便 Router 移植成功,新 Client 的 `Hub.sessions` 也是空的 — `session/follow` 流从来没人重新 `open`,dsh 端不知道 bridge 还想要这个 session 的事件 → Router 有 handler 但永远收不到 frame,session "silently dead"。`RecoverSubscriptions` 只调 `RPC.SessionCreate`,从不调 `Hub.Subscribe`。

**改动**(方案 B + Hub 同步重订):

```go
// host/router.go:Subscription 加 Handler 字段
type Subscription struct {
    SessionID string
    CWD       string
    Handler   MuxFrameHandler  // 新字段,Snapshot 用,Enumerate 不暴露
}

// 新增 Router.Snapshot()(Enumerate 同结构,但带 Handler)
func (r *Router) Snapshot() []Subscription { ... }

// host/lifecycle.go:tryRespawn 灌 Router
subs := oldCli.Router.Snapshot()
for _, sub := range subs {
    if sub.Handler != nil {
        cli.Router.Subscribe(sub.SessionID, sub.CWD, sub.Handler)
    }
}
// 然后才 oldCli.Close()

// host/host.go:RecoverSubscriptions 加 Hub 重订(review gap)
for _, sub := range c.Router.EnumerateSubscriptions() {
    got, err := c.RPC.SessionCreate(ctx, opts)
    // ... existing checks ...
    if c.Hub != nil {
        c.Hub.Subscribe(sub.SessionID, c.makeDispatchWrapper(sub.SessionID))
    }
    result.Reattached++
}
```

**为什么 Hub.Subscribe 之后 Router 不会双订**:`Hub.Subscribe` 是 last-wins(见 `stream.go` — 旧的 `streamID` 被 `queueCancelLocked` 取消,新的 streamId 在当前 generation 重新 mint);Router.Subscribe 也是 last-wins。所以 `RecoverSubscriptions` 多次调用幂等。

**测试**:
- `host_test.go::TestRouter_SnapshotTransfersActiveSubs` — Snapshot 含 Handler + 跨 Router 移植后还能 dispatch
- `host_test.go::TestRouter_EnumerateDoesNotExposeHandler` — Enumerate 仍不暴露 Handler(回归锁)
- `host_test.go::TestClient_RecoverSubscriptions_ReopensMuxStream` — Recover 后 mock 收到新 `open` 帧(`sessionToStream` 替换为新 streamId)+ push 帧能到 handler(review gap closure 锁)

**风险**:中 — `RecoverSubscriptions` 多调一次 `Hub.Subscribe`,但 last-wins 语义保证幂等;`Client.Subscribe` 的 wrapper 提取为 `makeDispatchWrapper` 共享,行为不变。

### 13.4 P2 — `$events/result` reply path(`host/client.go`)

**根因**:`/api/respond` 端点不存在(`stream-protocol.ts` 只 export `REMOTE_EVENT_RESULT_ENDPOINT = '$events/result'`)。bridge 走的二方 `client-response` envelope + `/api/respond` 路径在 dsh 0.1.2-rc.1 上返 HTTP 404。

**落地的改动**(`host/client.go` + `session.go::SendPermission`):host waterfall 回复走 typed RPC 方法 `SendWaterfallResult`,`SendPermission` 恒走这一条:

```go
// host/client.go:新增 host waterfall 回复方法,走标准 typed RPC envelope
func (c *RPCClient) SendWaterfallResult(ctx context.Context, clientID, eventID string, outcome WaterfallOutcomeEnvelope) error {
    body, _ := json.Marshal(map[string]any{
        "type":   "client-request",
        "rpcId":  newRPCID(),
        "method": "$events/result",
        "payload": map[string]any{"args": WaterfallResultEnvelope{
            ClientID: clientID,
            EventID:  eventID,
            Outcome:  outcome, // {kind:"result", value} | {kind:"next"} | {kind:"rejected", error}
        }},
    })
    return c.PostEnvelope(ctx, "$events/result", body)
}

// session.go::SendPermission
clientID := host.GetHostClientID()
if clientID == "" {
    sendErr = errors.New("dsh: no clientId captured from host $events ready frame; cannot send waterfall result")
} else {
    sendErr = d.cli.RPC.SendWaterfallResult(ctx, clientID, frameRpcID, envelope)
}
```

mux 顶层 `approval/requested` / `question/requested` 不再是入口:dsh 0.1.2-rc.1 不发这些 method(`handle_mux.go` 的 default 分支只 `recordAndCountUnknown` + warn,不开 permission),`/api/respond` 端点也不存在。因此 bridge 不保留 `/api/respond` 的二方 `client-response` 通路 —— `RPCClient.Respond` / `ApprovalResponse` / `QuestionResponse` 全部移除,`pendingSource` 也一并删掉(它只有 "host" 一个取值)。

**clientId 缓存**:不走 `translateHostEvent`。dsh 把 `$events` ready 握手作为 host stream item 推送(`value={type:"ready", clientId, host}`),`host/stream.go::dispatch` 在 host-stream item 路径解出 `value.clientId` 调 `host.SetHostClientID`,早于任何 host handler 安装(见 §3.8)。`SendPermission` 读 `host.GetHostClientID()`;为空时直接报错,不发出请求。

**测试**:`wire_waterfall_e2e_test.go` 的 approval / question e2e 走 `/api/$events/result`;`host_test.go::TestRPCClient_SendWaterfallResult_MatchesCanonicalWire` 锁 canonical wire 形状。`TestRPCClient_Respond_UsesClientResponseEnvelope` 保留锁 legacy envelope。

### 13.5 P3 — allow-list 加 `system/message` + `request/header`(`handle_mux.go::isSessionEventType`)

**根因**:bridge 把这两个 dsh event.type 当 unknown 丢弃,影响:
1. seq=0/1 缺位,`tr.active` 永不起,`handleTurnEnd` 不 emit `EventAgentResult`,`drainForRunResult` 收不到 result
2. 用户看不到 system prompt 注入 + LLM 配置(audit 角度)

**改动**:

```go
// handle_mux.go::isSessionEventType
func isSessionEventType(method string) bool {
    switch method {
    case "assistant/chunk", "assistant/message",
        // ...
        "system/message",        // 渲染后 system prompt(seq=2 in turn log)
        "request/header":        // LLM 配置 snapshot(seq=3)
        return true
    }
    return false
}
```

`system/message` / `request/header` 都没 dispatcher handler,`dispatcher.dispatch` 会走 unknownCount + warn(无害)。或者直接给它们一个 `handleDebugOnly` dispatcher(`dispatch.go` 已经有),完全静默。

**测试**:`dispatch_test.go` 加两个 case。

**风险**:低 — 只是加白名单。

### 13.6 P3 — 其他发现的小事

- **`host/stream.go` 删 `secrets.HasPrefix(streamId, "host-$events")` 假设**:dsh 这边 streamId 是 client-minted,`host-$events` 是 bridge 自己的约定,不是 dsh 约束。可保留。
- **server-side cancel**:`Unsubscribe` 发 `{type:"cancel", streamId}` 告诉 dsh 别再产生帧;bridge 当前不发。低优先级 — 浪费带宽但不致命。
- **server-side 心跳**:除 PongHandler 外,可以加 `SetPongHandler` 监控 server 是否活着(server 每 2s ping,我们 6s 没收到 pong 主动 close 触发 reconnect,比等 4s missed-heartbeat close 快)。可选优化。

### 13.7 修复顺序建议

按风险 / 收益:

1. **13.1 WS Pong handler** — 单文件改,5 分钟搞定,直接消掉 `unexpected EOF` 自激循环
2. **13.2 health probe** — 单文件改,改完 §13.1 联调,自激循环彻底消失
3. **13.3 Router 移植** — 跨 respawn 不丢订阅,长会话 daemon 重启后能恢复
4. **13.5 allow-list** — 5 行代码,补 audit + 让 `tr.active` 正确激活
5. **13.4 $events/result** — `SendWaterfallResult` 走 typed RPC;`SendPermission` 恒走这一条,caller 不感知

修完 13.1-13.3 后 `/review -a dsh` 应该能跑通(主流程不需要 approval,`autoAllowRunOncePermission` 走 auto-allow);13.4 是 review agent 跑 `bash`/`edit` 等需 approval 工具的卡点,13.5 是审计需求。

---

## 14. 验证记录(2026-09-13)

本节记录今天实机跑过的反向工程 + 验证步骤,方便后续 PR 引用:

### 14.1 dsh 版本与 wire 兼容性对比

```bash
$ pgrep -af dsh
node /home/devin/.pnpm/global/5/.pnpm/@deepseek-ai+dsh@0.1.5-rc.1_*/node_modules/@deepseek-ai/dsh/lib/bin.js --profile web --port 3081

$ gh api repos/deepseek-ai/deepseek-harness/compare/dsh-v0.1.2-rc.1...dsh-v0.1.5-rc.1 \
    --jq '{ahead_by, files: [.files[] | select(.filename | startswith("packages/")) | .filename]}'
{
  "ahead_by": 1486,
  "files": []   ← packages/ 字节级 0 改动
}
```

1486 commits / 300 changed files 全部在 `.agents/notes/`,wire 包零改动。**结论**:0.1.5-rc.1 wire 与 0.1.2-rc.1 字节一致,bridge 0.1.2-rc.1 适配仍然有效。

### 14.2 dsh server 端 wire 实测

```bash
$ curl -s --max-time 3 -o /dev/null -w "HTTP %{http_code}\n" http://127.0.0.1:3081/
HTTP 401                                                  ← auth gate,预期

$ curl -s --max-time 3 -o /dev/null -w "HTTP %{http_code} on /health\n" http://127.0.0.1:3081/health
HTTP 404 on /health                                       ← 验证 §11 health probe 404 行
```

### 14.3 reverse-engineer 三件套(写进 §0.4)

| 目的 | 文件 |
|---|---|
| wire envelope schema | `packages/client/connection/src/rpc-schema.ts` |
| dashboard caller | `packages/client/connection/src/client/rpc.ts`(`createWebConnectionRpc`) |
| server 端 WS mux + 心跳 + 逻辑流 | `packages/api/gateway/src/stream-server.ts` + `stream-protocol.ts` |
| waterfall result envelope | `packages/api/gateway/src/stream-protocol.ts`(`parseRemoteEventResult` + `REMOTE_EVENT_RESULT_ENDPOINT`) |
| waterfall `request.agent` strip | `packages/api/gateway/src/stream-protocol.ts::projectRemoteEventRequest` |

### 14.4 复现 `/review -a dsh` 卡死的最小日志

`/home/devin/.nightme/nightme.log` 17:20:28 附近 25 行,关键帧:

```
17:20:28.099  dsh: session created session-0973a00d-...
17:20:28.109  dsh.host: subscribed to session stream (immediate open) stream_id=sess-1
17:20:28.437  WARN dsh: mux unknown method method=system/message len=7291     ← §13.5
17:20:28.444  WARN dsh: mux unknown method method=request/header len=27606   ← §13.5
17:20:29.673  dsh.host: readLoop error err="ws: close 1006 abnormal closure: unexpected EOF" ← §13.1
17:20:29.673  dsh.host: subprocess exited unexpectedly; respawning
17:20:38.472  dsh.host: post-respawn recovery complete reattached=0 orphaned=0  ← §13.3
```

7 秒内:bios 帧(system/message + request/header)被丢、WS 被 server terminate(respawn 前的 surprise 切断)、respawn 完 recovery 看不到订阅 → Review 卡 "Working" 永不复原。

### 14.5 review-driven 闭环(review of fix-dsn diff,2026-09-13)

`/code-review` 拉了 dsh 对当前 diff 跑了 review,确认 §13.3 **只移植 Router 不够** — 新 Client 的 `Hub.sessions` 是空的,`session/follow` 流没有重开。修法已合进 §13.3:在 `RecoverSubscriptions` 里加 `c.Hub.Subscribe(sub.SessionID, c.makeDispatchWrapper(sub.SessionID))`。测试 `TestClient_RecoverSubscriptions_ReopensMuxStream` 验证 mock 端收到新 `open` 帧(`sessionToStream` 替换为新 streamId)+ push 帧能到 handler。

### 14.6 review-driven ping-deadline 修正(2026-09-13)

第二次 `/code-review` 抓到 §13.1 的 high-severity bug:**read deadline 只在 `readLoop` 顶 reset,不在 `SetPingHandler` 里 reset**。gorilla 把控制帧(ping/pong/close)直接 dispatch 到 handler,`ReadMessage` 不会返回 — 所以 idle session(只有 2s ping,没有业务帧)60s 后 deadline 过期,`ReadMessage` 返 i/o-timeout,`connectAndServe` 自杀重连。**修法**:`SetPingHandler` 闭包首行加 `conn.SetReadDeadline(time.Now().Add(wsReadDeadline))`。**回归锁**:`TestStreamHub_PingHandlerResetsReadDeadline` 验证 idle 200ms 后 mux 连接不重连。另外两条 finding(健康探测 stale doc + `EnumerateSubscriptions`/`Snapshot` DRY)已在 `health.go:run` 注释和 `router.go::snapshot` 私有 helper 里一并处理。


---

## 15. Liveness probe

`driver.Ping` goes through the capability surface (`api.Bridge.Health`),
where the relay implements `session.list` — the cheapest auth-gated
call, independent of session and agent state, which the shared host's
own health probe already makes (`internal/bridge/dsh/host/health.go`).

The question the probe asks is whether the host still answers at all:
a dsh session can be busy with a turn while the host answers, and a
wedged host answers nothing. The answer never reaches the model's
context.

A host that is not answering is what the probe exists to catch: the
host's `sessionController` being unavailable surfaces as
`gateway/service-unavailable`, and the probe reports it like any
other missing answer.

Tests: `internal/bridge/dsh/ping_test.go` (a capability surface whose
health probe speaks the session.list protocol against a fake host).
