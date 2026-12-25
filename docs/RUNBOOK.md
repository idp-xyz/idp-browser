# idp-browser 运维手册

适用：idp-browser 的四个程序。第 1 层是渲染池 idp-browser（idp-web 读取"正文由 JavaScript 生成"的网页时调用）和出网代理 idp-browser-proxy；第 2 层是浏览会话，即会话 Pod idp-browser-session 和会话管理服务 idp-browser-sessions（模型在成员确认过的网站上一步一步地浏览）。设计与取舍见 [`adr/ADR-0001-browser-design.md`](adr/ADR-0001-browser-design.md)；为什么要有它见平台仓库的 `docs/adr/browser-capability-plan.md`。本手册讲部署、设置、Chromium 镜像、排障；整平台在 compose 与 kind 上的验收是平台任务 L1-4，第 2 层的是 L2-4b。

## 1. 它是什么，怎么接

- 四个程序，两个镜像，两个命名空间：

  | Deployment | 命名空间 | 镜像与入口 | 副本 | 端口 |
  |---|---|---|---|---|
  | `idp-browser`（**renderer**：服务加 Chromium） | `idp-browser` | `idp-browser` | 2 | 8590 是 API，9590 是 `/healthz` `/readyz` `/metrics` |
  | `idp-browser-proxy`（**proxy**：出网代理） | `idp-browser` | `idp-browser-proxy` | 1，`Recreate` | 3128 是代理，3129 是管理口，9591 是运维口 |
  | `idp-browser-sessions`（**会话管理服务**：MCP 服务，不带浏览器） | `idp-browser` | `idp-browser-proxy`，`/idp-browser-sessions` | 1，`Recreate` | 8595 是 MCP（`/mcp`），9595 是 `/healthz` `/readyz` `/metrics` |
  | `idp-browser-session`（**会话 Pod**：一个 Pod 一个 Chromium，只给一个会话用） | `idp-browser-sessions` | `idp-browser`，`/idp-browser-session` | 2，就是同时的会话数 | 8591，只有管理服务到得了 |

  名字只差一个 s：命名空间 `idp-browser-sessions` 里是会话 Pod，叫 `idp-browser-sessions` 的 Deployment 在命名空间 `idp-browser` 里。
- 只有 **idp-web** 能调 renderer：NetworkPolicy 只放 `idp-web` 命名空间里 `app.kubernetes.io/component: web` 的 Pod 进 8590；每个请求还必须带 idp-web 用 ES256 签的调用者断言（受众是 `http://idp-browser.idp-browser.svc.cluster.local:8590/render`，请求体摘要，30 秒有效，只能用一次）。直连的、没签名的、签错的、过期的、重放的请求在起任何浏览器之前就被 401 拒绝。
- Chromium **没有别的出口**：renderer Pod 的出口策略只放代理的 3128 和 3129（外加 kube-dns，给服务解析代理的 Service 名；Chromium 自己不解析任何名字）。代理 Pod 才能出公网，且只放 80 与 443、减去 `internal/addr` 拒绝的全部 IPv4 段。
- **代理在内存里记着每次渲染**（renderer 渲染前用管理口登记一个随机令牌，渲染完注销并取回用量），所以一次渲染的登记和它的请求必须到同一个代理 Pod：Service 用 `sessionAffinity: ClientIP`，清单里 `replicas: 1`、策略 `Recreate`。代理 Pod 重启会让正在渲染的页面失败（`render_failed`），idp-web 可以再问一次；浏览会话的登记也在它的内存里，它重启，所有会话一起断。
- **管理服务经集群接口找会话 Pod**：列出、读、删命名空间 `idp-browser-sessions` 里的 Pod，别的什么都不能。会话结束就删掉它的 Pod，由 Deployment 建新的。它启动时先把那里的会话 Pod 全删掉（记得哪些用过的那个进程已经没了），删完之前没有新会话。
- **只有 idp-mcp 的网关调管理服务**：它在网关登记为目标 `browser`，工具按名字授权给智能体平台（idp-host）的角色，别的客户端看不到也调不了（平台仓库 `docs/adr/browser-layer2-design.md` 的 8c.4）；idp-mcp 的网络策略放行网关与登记服务到 8595。出厂的租户文件仍然不许任何租户用；给一个租户打开的步骤在平台仓库的 `deploy/kubernetes/RUNBOOK.md`。
- idp-web 需要的设置（平台任务 L1-3/L1-4）：renderer 的地址 `http://idp-browser.idp-browser.svc.cluster.local:8590/render`（也是签名的受众，两处必须逐字相同）、签名私钥（P-256，PEM；对应公钥放进 renderer 的 ConfigMap `idp-browser-caller-keys`）、调用者名 `idp-web`（renderer 只接受这一个）。

## 2. 部署

> **升级注意（已有的安装）：这一版起，代理的 Pod 要一个新的 Secret，命名空间 `idp-browser` 里的 `idp-browser-proxy-session-admin-key`（键 `session-admin.key`）。没有它，代理起不来，不用第 2 层也一样。** 代理的 Deployment 是 `Recreate`：旧的 Pod 先停，新的停在 `ContainerCreating`，在补上 Secret 之前 idp-web 的每次渲染都失败。所以先建 Secret，再 `kubectl apply -k`：
>
> ```bash
> kubectl -n idp-browser create secret generic idp-browser-proxy-session-admin-key --from-literal=session-admin.key="$(openssl rand -hex 32)"
> ```
>
> 同一次应用还会建出命名空间 `idp-browser-sessions`、会话管理服务和两个会话 Pod。要用第 2 层，先做完 2.1 的第 1 到 4 步；不用，按 2.1 的"关掉"把那两个 Deployment 的副本数设成 0。

```bash
# 1. 两个命名空间（restricted，带配额）
kubectl apply -f deploy/kubernetes/namespace.yaml
# 2. 密钥：都不在仓库里
openssl ecparam -name prime256v1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out idp-web-render.key    # idp-web 的签名私钥，交给 idp-web
openssl pkey -in idp-web-render.key -pubout -out caller.pub
kubectl -n idp-browser create configmap idp-browser-caller-keys --from-file=caller.pub=caller.pub
kubectl -n idp-browser create secret generic idp-browser-proxy-admin-key --from-literal=admin.key="$(openssl rand -hex 32)"
kubectl -n idp-browser create secret generic idp-browser-proxy-session-admin-key --from-literal=session-admin.key="$(openssl rand -hex 32)"   # 会话的管理密钥，与上一把不同；不用第 2 层也要有
# 3. RuntimeClass：在 deploy/kubernetes/settings.yaml 里选（runtimeClass 与 isolatedBy 两项），集群里要有它；渲染器与会话 Pod 都用它
# 4. 镜像换成构建出的、按摘要固定的（kustomization.yaml 的 images），再应用。第 2 层的对象也在里面，它要的东西见 2.1
kubectl apply -k deploy/kubernetes
for d in idp-browser-proxy idp-browser; do kubectl -n idp-browser rollout status deploy/$d; done
```

`/readyz` 在 renderer 上要两件事都对：Chromium 可执行文件在，代理的管理口应答。`kubectl -n idp-browser logs deploy/idp-browser` 里 `idp-browser listening` 之后才接请求。

**镜像**：`bash deploy/build.sh`（宿主上静态编译，`docker build --network none`），得到 `idp-browser:<提交>` 与 `idp-browser-proxy:<提交>`，推到自己的 registry，把 `kustomization.yaml` 里的 `registry.example.com/idp/...` 和 `sha256:000…` 换成真实值（按摘要，不用标签）。两个镜像里各有两个程序，第 2 层没有自己的镜像。

**在哪里改**：在自己的 overlay（例子在 2.1）或部署用的副本里改，不在本仓库里改：`tests/deploy` 核对这些清单的占位（镜像、接口服务器的地址）、配额与出厂的租户文件，改了 `make test` 就不过。

### 2.1 第 2 层：浏览会话

这一半的清单在一个 kind 集群上应用过（2026-12-24，Calico 与 gVisor，看到了什么见 ADR 第 5 节），没有在别的集群上，也没有在 Kata 上；第一次应用时逐条对照下面的检查。名字、键与命名空间就是清单里挂的。少一个 Secret 或 ConfigMap，要它的 Pod 就停在 `ContainerCreating`，`kubectl describe pod` 说是哪一个。

```bash
# 1. 命名空间：namespace.yaml 里两个都有
kubectl apply -f deploy/kubernetes/namespace.yaml

# 2. 命名空间 idp-browser
# 会话的管理密钥：代理与管理服务挂同一个 Secret。第 2 节建过了就跳过
kubectl -n idp-browser create secret generic idp-browser-proxy-session-admin-key --from-literal=session-admin.key="$(openssl rand -hex 32)"
# idp-mcp 网关的公钥：与 idp-web 验调用者用的是同一把，从它那里拿
kubectl -n idp-web get configmap idp-web-gateway-caller-keys -o jsonpath='{.data.caller\.pub}' > gateway-caller.pub
kubectl -n idp-browser create configmap idp-browser-gateway-caller-keys --from-file=caller.pub=gateway-caller.pub
# 管理服务给会话 Pod 签消息的一对：私钥只给管理服务
openssl genpkey -algorithm ed25519 -out manager.key
openssl pkey -in manager.key -pubout -out manager.pub
kubectl -n idp-browser create secret generic idp-browser-sessions-signing-key --from-file=manager.key=manager.key
# 日志里的哈希用的密钥
kubectl -n idp-browser create secret generic idp-browser-sessions-tag-key --from-literal=tag.key="$(openssl rand -hex 32)"

# 3. 命名空间 idp-browser-sessions：只有公钥
kubectl -n idp-browser-sessions create configmap idp-browser-session-manager-key --from-file=manager.pub=manager.pub
rm manager.key
```

| 命名空间 | 对象 | 键 | 内容 | 谁挂 |
|---|---|---|---|---|
| `idp-browser` | Secret `idp-browser-proxy-session-admin-key` | `session-admin.key` | 至少 32 字节，**不能与 `idp-browser-proxy-admin-key` 的 `admin.key` 相同**（相同、太短：代理退出码 2） | 代理、管理服务 |
| `idp-browser` | ConfigMap `idp-browser-gateway-caller-keys` | `caller.pub` | 网关的公钥，PEM，P-256；可多把（轮换用） | 管理服务 |
| `idp-browser` | Secret `idp-browser-sessions-signing-key` | `manager.key` | **私钥**，PEM（PKCS#8），Ed25519 | 管理服务 |
| `idp-browser` | Secret `idp-browser-sessions-tag-key` | `tag.key` | 至少 32 字节 | 管理服务 |
| `idp-browser-sessions` | ConfigMap `idp-browser-session-manager-key` | `manager.pub` | `manager.key` 的公钥，PEM，**只能有一把** | 会话 Pod |

**第 4 步，三处要按集群改的**：

- **接口服务器的地址**：`networkpolicy.yaml` 的 `sessions-egress` 第一条里 `203.0.113.20/32` 是占位，换成接口服务器自己的地址，不是 Service `kubernetes` 的 ClusterIP：

  ```bash
  kubectl -n default get endpointslices -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[*].endpoints[*].addresses[*]} {.items[*].ports[*].port}'
  ```

  打印的是地址与端口。有几个地址就写几个 `ipBlock`，每个 `/32`；端口策略里已有 6443 与 443，是别的就加上。控制面的地址变了，这里要跟着改。
- **RuntimeClass**：会话 Pod 与渲染器用同一个（`settings.yaml`）。看它有没有 `overhead`：`kubectl get runtimeclass gvisor -o jsonpath='{.overhead.podFixed}'`。有，每个 Pod 就按"自己的加 overhead"计入配额，而命名空间 `idp-browser-sessions` 的配额正好是两倍的副本数，一点不多：不加上去，旧的 Pod 没走完时新的就建不出来。要加多少见下面"改同时的会话数"的表。
- **租户**：`sessions-tenants.yaml` 出厂是 `default: {enabled: false}`，谁都不能用。写法见第 3 节"租户文件"，键是网关转发的租户 id。

三处写在一个 overlay 里的例子（`resources` 指向本仓库的 `deploy/kubernetes`；镜像也可以在这里用 `images` 换，名字写 `registry.example.com/idp/idp-browser` 与 `registry.example.com/idp/idp-browser-proxy`）：

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../idp-browser/deploy/kubernetes]
configMapGenerator:
  - name: idp-browser-sessions-tenants
    namespace: idp-browser
    behavior: replace
    files: [tenants.yaml]                 # 自己的租户文件，放在旁边
patches:
  - target: {kind: NetworkPolicy, name: sessions-egress, namespace: idp-browser}
    patch: |-
      - {op: replace, path: /spec/egress/0/to/0/ipBlock/cidr, value: "192.0.2.10/32"}
  - target: {kind: Deployment, name: idp-browser-session, namespace: idp-browser-sessions}
    patch: |-
      - {op: replace, path: /spec/replicas, value: 3}
  - target: {kind: ResourceQuota, name: idp-browser-sessions, namespace: idp-browser-sessions}
    patch: |-
      - {op: replace, path: /spec/hard, value: {pods: "6", requests.cpu: "3", requests.memory: 6Gi, limits.cpu: "12", limits.memory: 24Gi}}
```

`settings.yaml` 的两项不能这样改：它们在本仓库的 kustomization 里就已经写进各个对象，overlay 里再改那个 ConfigMap 不起作用。要用 Kata，在部署用的副本里改 `settings.yaml`。

**第 5 步，应用与检查**。次序不用管：管理服务在代理的管理口应答之前不就绪，会话 Pod 等着被认领。管理服务每次启动都先删掉已有的会话 Pod，所以第一次应用时日志里有几行 `a session pod was deleted`、`reason` 是 `before_start`，正常。

```bash
kubectl apply -k <自己的 overlay>
for d in idp-browser-proxy idp-browser idp-browser-sessions; do kubectl -n idp-browser rollout status deploy/$d; done
kubectl -n idp-browser-sessions rollout status deploy/idp-browser-session
kubectl -n idp-browser logs deploy/idp-browser-sessions      # idp-browser-sessions listening：pods 是 namespace idp-browser-sessions，tenants 是打开了几个租户
# 权限：前三个 yes，后两个 no
for v in "get pods" "list pods" "delete pods" "create pods" "get secrets"; do
  echo "$v: $(kubectl auth can-i $v -n idp-browser-sessions --as=system:serviceaccount:idp-browser:idp-browser-sessions)"
done
kubectl -n idp-browser port-forward deploy/idp-browser-sessions 9595 &
curl -s http://127.0.0.1:9595/readyz                         # ready；不是就看第 7 节
curl -s http://127.0.0.1:9595/metrics | grep -E 'cluster_api_up|pods'     # cluster_api_up 1，pods{state="fresh"} 等于副本数，pods{state="silent"} 0
```

**改同时的会话数**：一个会话一个 Pod，所以是 `session-pods.yaml` 的 `replicas`，**同时改 `namespace.yaml` 里 `idp-browser-sessions` 的配额**，不然多出来的 Pod 建不出来。管理服务不用重启。配额是副本数 R 的两倍乘以一个会话 Pod 的数（请求 500m 与 1Gi，上限 2 与 4Gi）：

| 配额 | 出厂（R = 2） | R 个副本 | RuntimeClass 有 `overhead` 时再加 |
|---|---|---|---|
| `pods` | 4 | 2R | 不加 |
| `requests.cpu` | 2 | R | 2R × overhead 的 cpu |
| `requests.memory` | 4Gi | 2R Gi | 2R × overhead 的 memory |
| `limits.cpu` | 8 | 4R | 2R × overhead 的 cpu |
| `limits.memory` | 16Gi | 8R Gi | 2R × overhead 的 memory |

别的上限：代理至多同时登记 64 个会话，全部会话合计 128 条连接（每个至多 32 条），都是代码里的常量；一次列表至多 200 个 Pod，多了就一个会话也不给。租户文件里没写 `concurrentSessions` 的租户，同时至多"就绪的会话 Pod 数减 1"个。调小副本数时，Kubernetes 挑哪个 Pod 删不看它有没有会话。

**重启与升级，对进行中的会话**：

| 动了什么 | 进行中的会话 | 别的 |
|---|---|---|
| 管理服务（升级、重启、改租户文件：ConfigMap 的名字跟着内容变，Pod 被换掉） | 全部结束：先等进行中的调用，至多 20 秒，再逐个结束。清单给的停止宽限是 60 秒 | 当天的配额清零。新的进程删完原有的会话 Pod 才就绪 |
| 代理（升级、重启） | 全部断：登记没了，下一次动作答 `session_ended`；代理还没起来时答 `unavailable` | 进行中的渲染以 `render_failed` 失败；代理不在时管理服务不就绪 |
| 会话 Pod 的 Deployment（升级、改设置） | 被换掉的 Pod 上的会话结束（`why` 多半是 `pod_gone`） | 新的先来、旧的再走（`maxSurge: 1`、`maxUnavailable: 0`），配额要有这个余地 |
| 一个会话 Pod（被人删掉、被驱逐、节点没了） | 那一个会话结束，成员的下一次调用答 `session_ended`；名额 10 秒左右回来 | 由 Deployment 再建一个 |
| 接口服务器一时不通 | 继续；只是开不了新的（`capacity`） | 管理服务不就绪；用过的 Pod 在它恢复后再删 |

所以升级挑没人用的时候：看 `idp_browser_sessions_live`。

**换密钥**（改 Secret 或 ConfigMap 不会自己换掉 Pod，要重启）：

- 会话的管理密钥：换 Secret，再 `kubectl -n idp-browser rollout restart deploy/idp-browser-proxy deploy/idp-browser-sessions`。渲染也会断一下。
- 签名的一对：会话 Pod 只认一把公钥，没有新旧并存的时候。Secret `idp-browser-sessions-signing-key` 与 ConfigMap `idp-browser-session-manager-key` 一起换，再重启管理服务；它启动时删掉所有会话 Pod，新的读新的公钥。
- 网关的：把新的公钥加进 `caller.pub`（两把并存），重启管理服务，网关换过去之后再去掉旧的。

**关掉**：

- 谁都不许用，东西留着：租户文件改回 `default: {enabled: false}`，不列租户，再应用。工具答 `tenant_disabled`。
- 连 Pod 也不要：在 overlay 里把 `idp-browser-sessions` 与 `idp-browser-session` 的 `replicas` 都写成 0。已经在跑的，先停管理服务，让它把会话逐个结束，再停会话 Pod：

  ```bash
  kubectl -n idp-browser scale deploy/idp-browser-sessions --replicas=0
  kubectl -n idp-browser wait --for=delete pod -l app.kubernetes.io/component=sessions --timeout=90s
  kubectl -n idp-browser-sessions scale deploy/idp-browser-session --replicas=0
  ```

  只用 `scale` 而不改 overlay，下一次 `kubectl apply -k` 又会把它们带回来。代理照旧要它的 Secret。

## 3. 设置

renderer（`cmd/idp-browser/main.go` 顶部有同一张表；密钥一律读文件，不读环境变量）：

| 设置 | 缺省 | 说明 |
|---|---|---|
| `IDP_BROWSER_LISTEN` / `_METRICS` | `127.0.0.1:8590` / `127.0.0.1:9590` | 非回环地址要 `IDP_BROWSER_PRIVATE_NETWORK=true`（运维声明：只有 idp-web 到得了） |
| `IDP_BROWSER_CALLER_KEYS_FILE`、`_CALLER_AUDIENCE`、`_CALLER` | 必填、必填、`idp-web` | idp-web 的公钥（可多把，轮换用）、受众、唯一被接受的调用者 |
| `IDP_BROWSER_POOL` | 2 | Chromium 进程数，也是同时渲染数；一个进程一次只渲染一页 |
| `IDP_BROWSER_RECYCLE_AFTER` | 50 | 一个进程渲染这么多次后换新 |
| `IDP_BROWSER_RECYCLE_MEMORY_MB` | 1024 | 一次渲染后进程树的内存比这个进程**第一次渲染时的基线**多出这么多，就换新（看增长，不看绝对值） |
| `IDP_BROWSER_RENDER_MEMORY_MB` | 1536 | 渲染**期间**进程树的内存比**渲染开始时的基线**（上下文刚建好）多出这么多，渲染以 `render_failed` 结束、进程被杀（0 关闭）。看增长而不是绝对值：不同内核的 /proc 记法不同（gVisor 里 statm 的 shared 恒为 0，空闲的 headless-shell 树就量出约 1.6 GiB），基线抵消这个常数。内存的读法：`/proc/<pid>/status` 的 `RssAnon`（匿名页：页面分配的东西，不含共享库），没有就用 statm 的驻留减共享，共享为 0 就用整个驻留集 |
| `IDP_BROWSER_NO_SANDBOX` + `IDP_BROWSER_ISOLATED_BY` | `false` + 空 | `--no-sandbox` 只在 Pod 跑在 gVisor 或 Kata 下才允许：设了前者而后者不是 `gvisor` 或 `kata`，服务**拒绝启动**（退出码 2） |
| `IDP_BROWSER_PROFILE_DIR` | `/profile` | 浏览器配置目录；清单里是内存 tmpfs。启动时会清掉上次被杀留下的 `p*-*` 目录 |
| `IDP_BROWSER_PROXY`、`_PROXY_ADMIN`、`_PROXY_ADMIN_KEY_FILE` | 必填 | 代理的 `host:port`、管理口 URL、共享密钥（至少 32 字节） |
| `IDP_BROWSER_TIMEOUT_MS` / `_MAX_TIMEOUT_MS` | 15000 / 60000 | 请求没给 `timeoutMs` 时的时间；请求能要的最大值 |
| `IDP_BROWSER_MAX_BYTES` / `_MAX_MAX_BYTES` | 5 MiB / 20 MiB | HTML 的上限 |
| `IDP_BROWSER_SCROLL` | `true` | 页面稳定后滚到底一次，触发懒加载 |
| `IDP_BROWSER_SETTLE_MS` | 5000 | load 之后最多等网络和 DOM 安静这么久 |
| `IDP_BROWSER_QUEUE_WAIT_MS` | 2000 | 没有空闲浏览器时，请求最多等这么久，然后 `render_busy` |
| `IDP_BROWSER_MAX_REQUESTS`、`_MAX_TOTAL_BYTES`、`_MAX_RESPONSE_BYTES` | 空（用代理的） | 每次渲染向代理要的预算，只会被代理压低，不会被抬高 |
| `IDP_BROWSER_BLOCK_TYPES` | `image,media,font` | 渲染器根本不取的资源类型（CDP 的 Fetch 按类型拒绝）：文本阅读用不到，却是现代页面的大部分请求和字节。响应里计入 `skipped`（不进 `requests`、不进 `blocked`、不占请求预算），指标 `idp_browser_requests_skipped_total`。设了但为空：什么都不拒。`document` 不可拒绝。每次渲染最多跳过 10 倍请求预算个，之后按普通请求计（防页面循环重试失败的图片）。 |
| `IDP_BROWSER_PORTS` | 80,443 | 页面可以用的端口；**必须与代理的相同** |
| `IDP_BROWSER_USER_AGENT` | Chromium 自己的 | |
| `IDP_BROWSER_TEST_ORIGINS` | 无 | **只给测试**：不受地址规则约束的 `host:port`。`tests/deploy` 保证清单里没有它 |

proxy（`cmd/idp-browser-proxy/main.go`）：`IDP_BROWSER_PROXY_LISTEN`（3128）、`_ADMIN_LISTEN`（3129）、`_ADMIN_KEY_FILE`、`IDP_BROWSER_PORTS`（80,443）、`_PROXY_MAX_REQUESTS`（300）、`_PROXY_MAX_BYTES`（20 MiB）、`_PROXY_MAX_RESPONSE_BYTES`（10 MiB）（三个是上限）、`IDP_BROWSER_DIAL_FAMILY`（`prefer-ipv4` 缺省，也可 `dual`、`ipv4-only`、`ipv6-only`，写错启动失败）、`_PROXY_MAX_CONNS`（256）。

代理一侧的浏览会话（第 2 层，ADR D15 到 D19；Kubernetes 的清单和平台的 compose 设了第一项，没有设第二项）：

| 设置 | 缺省 | 说明 |
|---|---|---|
| `IDP_BROWSER_PROXY_SESSION_ADMIN_KEY_FILE` | 无 | 会话管理服务的密钥文件（至少 32 字节，不能与 `_ADMIN_KEY_FILE` 相同）。没有它就没有会话：`/v1/sessions/…` 的每个调用都答 401。空的、太短的、与渲染器相同的：启动失败，退出码 2 |
| `IDP_BROWSER_PROXY_SESSION_DENY_HOSTS` | 无 | 任何会话都不许去的主机，逗号分隔，至多 500 条：准确的主机名，或 `*.example.com`（它之下的所有名字，不含 `example.com` 本身，要两个都写）。写错一条就启动失败。渲染不受影响 |

会话的上限是代码里的常量，没有设置能抬高：寿命 60 分钟、窗口 30 秒、每个会话 32 条连接、全部会话 128 条（`_PROXY_MAX_CONNS` 小于 256 时是它的一半）、每个会话合计 5,000 条隧道/请求与 300 MiB。每个页面的预算就是上面给渲染的三个上限（`_PROXY_MAX_REQUESTS`、`_PROXY_MAX_BYTES`、`_PROXY_MAX_RESPONSE_BYTES`）：调它们，会话的页面跟着变。请求数是代理看得见的：CONNECT 隧道与明文请求，不是 TLS 里面的。

会话 Pod（`cmd/idp-browser-session/main.go`，ADR D20 到 D26、D37、D41、D42；Kubernetes 上是 `session-pods.yaml`，平台的 compose 里是服务 `browser-session`，两个副本）：与渲染器同一个镜像，入口换成 `/idp-browser-session`。消息的格式见 README"The messages of a session pod"。

| 设置 | 缺省 | 说明 |
|---|---|---|
| `IDP_BROWSER_SESSION_LISTEN` | `127.0.0.1:8591`（清单：`0.0.0.0:8591`） | 收消息的地址；非回环地址要 `IDP_BROWSER_PRIVATE_NETWORK=true`（运维声明：只有会话管理服务到得了） |
| `IDP_BROWSER_SESSION_MANAGER_KEY_FILE` | 必填 | 管理服务的**公钥**：一个 PEM，Ed25519。造一对：`openssl genpkey -algorithm ed25519 -out manager.key && openssl pkey -in manager.key -pubout -out manager.pub`，私钥只给管理服务 |
| `IDP_BROWSER_SESSION_WRITABLE_DIRS` | 必填 | 容器里**每一个**可写的目录，逗号分隔，例如 `/profile,/tmp,/dev/shm`；其中要有配置目录。启动时有一个不存在或不空，就以退出码 1 不启动（它不删任何东西）。认领时在配置目录里留一个文件 `claimed`，之后同一个配置目录上不会再起来。**这张表要是全部**：启动时照 `/proc/self/mountinfo` 核对，见下 |
| `POD_UID` | 随机 | 消息绑定的身份：Kubernetes 里用 downward API 给 `metadata.uid` |
| `IDP_BROWSER_SESSION_MEMORY_MB` | 1536 | 浏览器进程树比认领时多出这么多，会话就结束（`memory`）。看增长，同 `_RENDER_MEMORY_MB` |
| `IDP_BROWSER_SETTLE_MS`、`_CHROME`、`_PROFILE_DIR`、`_NO_SANDBOX`、`_ISOLATED_BY`、`_PORTS`、`_TEST_ORIGINS` | 同渲染器 | |
| `IDP_BROWSER_TEST_TRUST_SPKI` | 无 | **只给测试**：公钥的 SHA-256（base64，逗号分隔）。Chromium 对用这把公钥的证书不问是谁签的，于是验收里自己的 https 站点打得开。设了就在日志里警告；格式不对：启动失败，退出码 2。`tests/deploy` 保证清单里没有它。Pod 自己取 `robots.txt` 不看它，看 Go 的 `SSL_CERT_FILE`：指到测试 CA 的 PEM 文件就行（要是只读挂载）；**设了它，公网的根证书就都不算数了**，这个 Pod 只打得开测试站点 |

代理的地址、凭据、寿命、空闲、每个动作的时间随认领来，不是设置。退出码：0 会话结束了（不管为什么），1 起不来（目录不空、有没写进去的可写处、Chromium 起不来），2 设置不对。没有指标，也没有运维口：探活用 `GET /v1/identity`。

**启动时核对可写的地方**（`internal/session/mounts.go`，ADR D37）：根文件系统必须只读，每一处可写的挂载都必须在 `_WRITABLE_DIRS` 里或在其中一个目录之下，否则退出码 1。不用写的只有 Kubernetes 与运行时自己挂的：`/proc`、`/sys` 与 cgroup、`/dev` 和它下面的 `devpts`、`mqueue` 与设备文件、`/etc/hosts`、`/etc/hostname`、`/etc/resolv.conf`、`/dev/termination-log`。**`/dev/shm` 要写**：谁都能往里写。清单里是 `/profile,/tmp,/dev/shm`，正是那三个 `emptyDir`；给这个 Pod 加卷，要么只读，要么写进来，而且启动时是空的。`/profile` 在节点的盘上（不是 `medium: Memory`）：`claimed` 这个标记要在容器重启之后还在。

会话管理服务（`cmd/idp-browser-sessions/main.go`，ADR D27 到 D36、D39；在代理的镜像里，入口 `/idp-browser-sessions`；Kubernetes 上是 `sessions.yaml`，平台的 compose 里是服务 `browser-sessions`）：网关后面的 MCP 服务，`POST /mcp`。**只能有一个**：会话表、配额、用过的 Pod 都在它的内存里，它重启，所有会话结束、当天的配额清零。停的时候先等进行中的调用（至多 20 秒），再逐个结束会话（告诉代理与 Pod），所以停止的宽限至少给 40 秒，清单给 60。工具与原因码见 README"The tools of the session manager"。下表的名字都以 `IDP_BROWSER_SESSIONS_` 开头，最后一行除外：

| 设置 | 缺省 | 说明 |
|---|---|---|
| `LISTEN` / `METRICS` | `127.0.0.1:8592` / `127.0.0.1:9592`（清单：`0.0.0.0:8595` / `0.0.0.0:9595`） | MCP 的地址；`/healthz` `/readyz` `/metrics` 的地址。两个都是：非回环地址要 `IDP_BROWSER_PRIVATE_NETWORK=true`（运维声明：网络策略限定了谁到得了） |
| `CALLER_KEYS_FILE`、`CALLER_AUDIENCE` | 必填 | 网关调用者断言的公钥（P-256 PEM，可多把）；受众，与网关里登记这个目标的地址逐字相同，例如 `http://browser-sessions:8592/mcp`；清单里是 `http://idp-browser-sessions.idp-browser.svc.cluster.local:8595/mcp`。没有"不验"的模式 |
| `SIGNING_KEY_FILE` | 必填 | 给会话 Pod 签消息的**私钥**（PEM，PKCS#8，Ed25519）；Pod 拿公钥（`IDP_BROWSER_SESSION_MANAGER_KEY_FILE`） |
| `PODS` | 无；它与 `KUBE_NAMESPACE` **恰好设一个** | 会话 Pod 的 `host:port`，逗号分隔（静态名单，给 compose）。一个名字解析出几个地址就是几个 Pod；同一个 Pod 列两次（服务名与容器名都写），两个都不用 |
| `KUBE_NAMESPACE` | 无；同上（清单：`idp-browser-sessions`） | 会话 Pod 所在的命名空间：经集群接口找，也经它删，用 Pod 的服务账号（那个命名空间里 Pod 的 `get`、`list`、`delete`）。**启动时那里合乎 `KUBE_SELECTOR` 的 Pod 全部删掉**。接口的地址取 `KUBERNETES_SERVICE_HOST` 与 `_PORT`，令牌与 CA 取 `/var/run/secrets/kubernetes.io/serviceaccount`，都不是设置 |
| `KUBE_SELECTOR` | 有 `KUBE_NAMESPACE` 时必填（清单：`app.kubernetes.io/component=session`） | 哪些 Pod 是会话 Pod：`标签=值`，几个就用逗号隔开 |
| `KUBE_PORT` | 8591 | 会话 Pod 收消息的端口 |
| `KUBE_NOT_READY_S` | 180（清单没有设） | 一个 Pod 不就绪多少秒之后被删掉（30 到 3600），由 Deployment 再建。**要比节点拉一次镜像长**，否则新节点上的 Pod 会被一遍遍删掉重来 |
| `PROXY` | 必填 | 代理的 `host:port`，**会话 Pod 到得了的那个**（3128）。Kubernetes 上写名字就行：会话 Pod 没有 DNS，由管理服务在每次认领时解析，把地址告诉它（优先 IPv4） |
| `PROXY_ADMIN`、`PROXY_ADMIN_KEY_FILE` | 必填 | 代理管理口的 URL（3129，本服务到得了的）；**会话**的管理密钥，与代理的 `_PROXY_SESSION_ADMIN_KEY_FILE` 相同，别的谁都不给 |
| `TAG_KEY_FILE` | 必填 | 日志里代替会话、租户、成员的哈希用的密钥，至少 32 字节（`openssl rand -hex 32`）。换了它，前后的日志对不上。两个密钥文件都要 32 字节到 4 KiB，PEM 文件至多 64 KiB，超出就不启动；文件权限不查（别的二进制也不查），由挂载的人管。清单用 Kubernetes 缺省的 0644：那个 Pod 里只有这一个进程。要收紧成 `defaultMode: 0440`，得同时给 Pod 加 `fsGroup`，不然用户 10602 读不到 |
| `TENANTS_FILE` | 无 | 租户文件，见下。没有它，谁都不能用（启动时有一行警告） |
| `LIFE_S`、`IDLE_S` | 3600、600 | 会话的寿命（至多 3600）、空闲多久就结束（至多 3600） |
| `ACTIONS`、`BITS` | 30、240 | 成员一次确认管多少个页面看得见的动作、合计多少比特。**只能调小**：这是负责人接受的数 |
| `CALLS` | 200 | 一个会话至多多少次工具调用 |
| `CALL_S` | 50 | 一次调用开始多少秒之后不再开始新的一步（50 到 600；50 是打开一个地址最多要等的：列出 Pod 2，问它们的身份 1.5，解析代理的名字 1.5，登记与认领 9，动作 36）。网关与 idp-host 都等 60 秒，要调就一起调。已经开始的总是做完、收拾好，所以最坏的一次会再多十几秒 |
| `IDP_BROWSER_PORTS`、`IDP_BROWSER_TEST_ORIGINS` | 同渲染器 | 端口列表要与代理、会话 Pod 的相同 |

只设了 `KUBE_SELECTOR`、`KUBE_PORT` 或 `KUBE_NOT_READY_S` 而没有 `KUBE_NAMESPACE`，是设置错误，退出码 2。

**租户文件**（清单里是 `sessions-tenants.yaml`；YAML，启动时读一次；不认识的键是错误，退出码 2；形状同 idp-web 的）。租户有自己的一条就只看那一条，不从 `default` 继承；缺省值就是下面写的数：

```yaml
default: {enabled: false}
tenants:
  acme:
    enabled: true
    denyHosts: ["intranet.example.com", "*.intranet.example.com"]   # 写法同代理的 _SESSION_DENY_HOSTS：准确的名字，或 *.后缀（不含它自己）
    memberConcurrentSessions: 1      # 一个成员同时
    memberDailySessions: 20          # 一个成员每天（UTC）
    concurrentSessions: 1            # 租户同时；不写：会话 Pod 的个数减 1，至少 1（Kubernetes 上数就绪的）
    dailySessions: 100               # 租户每天
    dailyBytes: 2147483648           # 租户每天，进出合计，会话结束时才计
    siteIntervalMs: 2000             # 对同一个网站两次加载之间至少隔多久，至多 10000；不够就等
    forms: false                     # 智能体可以替成员填表单、成员在卡片上确认后提交（ADR D43 到 D48）。打开之前先看 3.1
    sessionSubmissions: 10           # 一个会话至多提交几次；三个数都只在 forms 打开时有用，明确没发出去的不算
    memberDailySubmissions: 20       # 一个成员每天（UTC）
    dailySubmissions: 100            # 租户每天
```

### 3.1 打开表单（`forms: true`）

关着的时候（缺省）：`browser_form` 与 `browser_submit` 在工具清单里，调用都答 `forms_disabled`；快照与别的工具的答复同没有这个功能时逐字相同。打开的次序不能换，**租户的开关最后**：

1. idp-host 的新版本（契约里 `browser_submit` 每次都要成员确认、参数逐字交给卡片；需要确认的工具与结果上限的名单里有这两个工具）。先于它打开，提交可能没有卡片。
2. Workspace 的新版本（卡片会画 `fields`、`blank`、`preset`、`added`、`repeat`）。
3. idp-browser：会话 Pod 与会话管理服务一起换（同一个镜像版本）。只换管理服务，旧的会话 Pod 不认识表单的消息，会话以 `pod_failed` 结束。
4. 网关：给新工具授权、发布新的工具清单（工具的说明变了，`browser_open` 与服务的总说明也变了，网关锁着的摘要要重新审过）。
5. 租户文件里 `forms: true`，重新应用。这会重启管理服务：所有会话结束，当天的配额与"今天发过什么"的记录清零。

关掉：把 `forms` 改回 `false` 重新应用，别的不用动。

**会话 Pod 要多几个**：打开表单的地方至少 4 个（`session-pods.yaml` 的 `replicas`，出厂是 2；`namespace.yaml` 里那个命名空间的配额是照这个数的两倍写的，要一起调）。有表单等着成员看的会话空闲 20 分钟才结束（别的 10 分钟），一直占着它的 Pod；提交过之后去别的网站要另开一个会话，旧的在新的开成之后才结束，那一刻要两个 Pod。没有空的就答 `capacity`，旧的会话留着。

## 4. Chromium 镜像

- **用的是什么**：chromedp 的 `headless-shell`（Docker Hub `chromedp/headless-shell`，基于 Debian trixie-slim），Chromium **159.0.8154.13**，多平台索引的摘要 `sha256:381353d3530ab9d579d2fe8b9c0f4519c995617f5a71daf6bb649e2d12005bd9`（`deploy/Dockerfile` 里的 `CHROMIUM_IMAGE`）。许可：Chromium 与其第三方组件各自的许可（BSD-3-Clause 为主），驱动库 chromedp 与 cdproto 是 MIT。
- **为什么是它**：官方 Chromium 构建的无头外壳（不带窗口系统，没有 GUI 的依赖），固定版本、有摘要；Debian 的 `chromium` 包要么跟着发行版更新、不能按摘要固定，要么要 apt 联网构建。最终镜像是 `FROM scratch`，只拷出 Chromium 的目录、它和 NSS、fontconfig 要用的共享库、字体：没有 shell、没有 apt、没有 coreutils。
- **加入平台的镜像镜像清单**（`releases/mirror-images.yaml`，平台任务 L1-4 做）：

  ```yaml
  - source: docker.io/chromedp/headless-shell@sha256:381353d3530ab9d579d2fe8b9c0f4519c995617f5a71daf6bb649e2d12005bd9   # mirror:upstream (an entry of the list names the source)
    tag: "159.0.8154.13"
    target: ghcr.io/idp-xyz/mirror:docker.io__chromedp__headless-shell__159.0.8154.13
  ```

  （2026-11-23 经 docker.m.daocloud.io 与 docker.1ms.run 两个镜像站得到，两者一致，Docker Hub 当时 502：按清单头部的说明加 `resolvedVia: mirrors`，等 GitHub 上跑过一次后删掉。）`deploy/Dockerfile` 的 `CHROMIUM_IMAGE` 缺省已经是镜像的引用（同一个摘要），不需要在平台里再换。
- **本机没有它时**：Docker Hub 拉不动是常态。`bash tools/pull_image.sh docker.io/chromedp/headless-shell@sha256:381353…`（平台仓库，带重试）；还不行就用 crane，经镜像站，再 `docker load`：

  ```bash
  crane pull --platform linux/amd64 docker.m.daocloud.io/chromedp/headless-shell@sha256:381353d3530ab9d579d2fe8b9c0f4519c995617f5a71daf6bb649e2d12005bd9 hs.tar
  docker load -i hs.tar && docker tag <载入时打印的名字> chromium-base:159   # 载入的名字是 ...:i-was-a-digest
  make test-browser CHROMIUM_IMAGE=chromium-base:159
  ```
- **跟进 Chromium 的安全更新**：Chromium 每四周一个大版本，安全修复更勤。节奏：每月第一个工作日看 `crane ls docker.io/chromedp/headless-shell`（或镜像站）有没有新的稳定版本；**有安全公告（CVE）的版本立即跟，其余每月一次**。步骤：取新版本的索引摘要 → 改 `deploy/Dockerfile` 的 `CHROMIUM_IMAGE` 与镜像清单（tag 和 digest）→ `make test-browser`（要全绿）→ 构建、扫描（`tools/scan_images.sh`）→ BOM 升级。Chromium 落后一个月以上，要在运维记录里写明理由。

## 5. 隔离：本机与 Kubernetes

- **Kubernetes**：renderer Pod 用 gVisor 或 Kata 的 RuntimeClass（`settings.yaml`），Chromium 以 `--no-sandbox` 运行（`IDP_BROWSER_NO_SANDBOX=true` 加 `IDP_BROWSER_ISOLATED_BY`）。原因：Chromium 自己的沙箱要用户命名空间，Pod 的 seccomp（`RuntimeDefault`）不给；放开 seccomp 比不用 Chromium 沙箱更糟。容器的安全边界就是 RuntimeClass：根文件系统只读、非 root（10600）、`capabilities: drop ALL`、无服务账号令牌、内存和 CPU 上限，配置目录与 `/tmp` 是内存 tmpfs，Pod 里没有任何秘密（只有 idp-web 的公钥和与代理共享的管理口密钥，后者 Chromium 进程拿不到：它的环境是空的，`NoInheritEnv`）。**这个设置是运维的声明，服务无法验证它**：别在没有 RuntimeClass 的集群里设 `IDP_BROWSER_ISOLATED_BY`。
- **本机与测试**：不设 `IDP_BROWSER_NO_SANDBOX`，Chromium 用自己的沙箱。Docker 默认的 seccomp 档会拦用户命名空间，所以 `make test-browser` 用 `--security-opt seccomp=unconfined`，同时 `--cap-drop ALL`、`--read-only`、用户 10600、内存 6 GiB。要在 gVisor 下跑同一套测试：`IDP_BROWSER_TEST_NO_SANDBOX=gvisor`，容器用 `--runtime=runsc`。
- **compose**（平台任务 L1-4）：renderer 和 proxy 两个服务，renderer 放在只能到 proxy 的内部网络上，proxy 放在能出网的网络上；用 `runtime: runsc`（如果主机有）。没有 runsc 就不要设 `IDP_BROWSER_NO_SANDBOX`，把 seccomp 档放开（`seccomp:unconfined`）让 Chromium 用自己的沙箱。第 2 层的两个服务（`browser-sessions`、`browser-session`）在 profile `browsing` 里，不开这个 profile 就不起；它们和代理共用一个内部网络 `sessionnet`，会话容器只在这一个网络上。compose 只给一个可信的人用（ADR 第 5 节）。

## 6. 日志与指标

- renderer：JSON 日志，每个渲染一行 `render`（状态、请求数、拒绝数、字节、毫秒，**没有 URL**）；失败一行 `render refused or failed`（原因码与消息）。`caller assertion refused` 是被拒的请求，原因在 `why`，调用者看到的只有 401。
- proxy：每个请求一行 `egress`：`render`（渲染 id）、`host`、`port`、`decision`（`allow`/`deny`）、`reason`、`bytes`、`ms`。**没有路径、查询串、请求体**（代码里没有这样的字段）。`reason`：`ok`，或 `no_credential` `unknown_render` `bad_token` `expired`（没有活的凭据，渲染 id 为空）、`port`、`bad_host`、`not_public`（地址不是公网）、`unresolved`、`limit_requests` `limit_bytes` `limit_response`、`deadline`、`upstream`。
- proxy，浏览会话的行：同样的字段（`render` 是会话登记的 id），多 `session` 与 `tenant`（管理服务给的哈希）。多出的 `reason`：`window_closed`、`denied_host`、`limit_page_requests` `limit_page_bytes`（这一页不再有请求，会话还在）、`limit_session_requests` `limit_session_bytes`（会话结束了）、`limit_connections`（这个会话满 32 条）、`limit_all_connections`（全部会话满了）。带 `count` 的行是**汇总**：这么多个请求因为这个原因被拒，没有各自的行，主机为空；`window_closed` 的拒绝只有汇总，在下一次开窗口或会话结束时写。放行过、后来被窗口切断的隧道是 `decision: allow`、`reason: window_closed`，正常。
- 会话管理服务：每次工具调用一行 `audit`：`tool`、`decision`（`allowed`、`refused` 是规则说不、`failed` 是没做成）、`reason`（`ok` 或原因码）、`ms`、`tenant`（租户 id，原样）、`caller`（租户与成员合起来的带密钥哈希）、`session`（会话标识的哈希，**与代理 `egress` 行里的 `session` 相同**）、`host`（只有主机名）。**没有**地址、路径、查询、编号、页面上的字、会话标识、成员。`browser_submit` 的行多四项：`sent`（`no`、`yes`，或 `unknown`：放出去了，没人知道到了没有）、`fields`（卡片上有值的字段数）、`bytes`（替成员写的字节数）、`content`（发往哪里、发了什么的带密钥哈希，**同一个成员同一天发同样的东西，哈希相同**；核对"是不是发了两次"用它）。表单被拒是 `decision: refused` 加原因码；网站答了、只是答的不能看（`204`、文件、`307`），仍是 `allowed`、`ok`、`sent: yes`。会话结束一行 `session ended`：`why`（`closed`、`idle`、`life`、`calls`、`replaced`、`not_opened`、`stopped`、`panic`、`pod_gone`：Pod 没了，或它的地址已经是另一个 Pod 的、`stranger`：Pod 自报了别的身份，或原因码）、`calls`、`seconds`、`bytes`。没带有效断言的调用是 `caller assertion refused`，对方看到 403。
- 会话管理服务的 `/metrics`，都以 `idp_browser_sessions_` 开头：`calls_total{tool,outcome}`、`refused_total{reason}`（没做成的也在里面）、`live`、`pods{state}`（`fresh`、`claimed`、`ended`、`silent`：不答话；`stranger`：自报的身份与名单上的不同；`twice`：一个身份列了两次；每 15 秒看一次；Kubernetes 上只数在运行、就绪、不在终止的，接口不答时全是 0）、`pods_refused_total{reason}`（后两种，每看一次计一次）、`claims_total{outcome}`（`ok`、`failed`、`already_claimed`）、`already_claimed_total`、`windows_opened_total`、`budget_refused_total`、`ended_total{why}`、`panics_total`、`forms_total{outcome}`（两个表单工具的每次调用：`ready` 给出了参数、`incomplete` 还缺东西、`sent`，或原因码）。Kubernetes 上还有：`cluster_api_up`（1：接口上一次照办了；0：没答、拒绝了，或还没问过）、`pods_not_ready`（现在不就绪、也还没到时间的会话 Pod）、`cluster_api_failures_total{call}`（`list`、`get`、`delete`）、`pods_deleted_total{reason}`（`used`：有过会话，或收到过认领；`before_start`：启动时就在的；`stranger`：自报别的身份；`not_ready`：迟迟不就绪）。
- 会话管理服务在 Kubernetes 上的日志：`a session pod was deleted`（`pod` 是 UID，`name`、`reason` 同上面的标签）；接口的失败是 `the session pods cannot be listed`、`a session pod was not deleted`、`a session pod was not taken away`，`err` 说是哪一个调用、答了什么。失败之后隔 1、2、4 秒……至多 30 秒再试，平时每 5 秒收拾一次。
- 会话管理服务的告警建议（仓库里没有告警规则的对象，运维口 9595 只有 `observability` 命名空间到得了）：

  | 条件（指标都以 `idp_browser_sessions_` 开头） | 说明什么 |
  |---|---|
  | `already_claimed_total > 0` | 有第二个管理服务在用同一批 Pod，或 Pod 在说谎。立即看 |
  | `pods_refused_total` 增加 | Pod 自报的身份与接口说的不同：当成被攻破了看。静态名单里也可能是同一个 Pod 列了两次 |
  | `ended_total{why="pod_gone"}` 增加 | 会话中途 Pod 没了。升级会话 Pod 时是正常的；别的时候看节点：驱逐（`kubectl -n idp-browser-sessions get events`）、内存、节点失联 |
  | `cluster_api_up == 0` 超过 2 分钟 | 开不了新会话，用过的 Pod 也删不掉；进行中的会话不受影响 |
  | `cluster_api_failures_total` 一直增加，而 `cluster_api_up` 时有时无 | 接口时好时坏，或三个动词里少了一个（看 `call`） |
  | `pods{state="silent"} > 0` 超过 5 分钟 | kubelet 说 Pod 就绪，管理服务却问不到它：多半是网络策略。这样的 Pod 不会被删 |
  | `pods_not_ready > 0` 超过 10 分钟 | 会话 Pod 起不来。短时间不为 0 是正常的：每个会话之后都有一个新的在起 |
  | `pods_deleted_total{reason="not_ready"}` 增加 | 同上，而且已经在一遍遍地删了重来 |
  | `refused_total{reason="capacity"}` 增加 | 会话 Pod 不够，或租户同时的会话满了，看日志的 `why` |
  | `refused_total{reason="unavailable"}` 增加 | 代理的管理口不通，或密钥不对 |
  | `panics_total > 0` | 程序的错误，日志里有 |
  | `forms_total{outcome="sent_unknown"}` 增加 | 有表单放出去了，不知道到没到：成员已经被告知。偶尔一个是网站的事；接连几个看日志 `a call failed` 的 `why`：代理的窗口关不上、Pod 不按时答 |
  | `forms_total{outcome="form_mismatch"}` 占比高 | 模型抄参数抄错（换了模型之后看这个），或有页面、有人在改卡片上的东西：没有一个发出去 |

  表里的计数从启动起就有，值是 0，`increase()` 看得到第一次：`already_claimed_total`、`budget_refused_total`、`windows_opened_total`、`panics_total`，`pods_refused_total` 的两个原因，`claims_total` 的三个结果，`refused_total` 的 `capacity`、`unavailable`、`pod_failed`，`ended_total` 的 `pod_gone`、`stranger`，`forms_total` 的 `sent`、`sent_unknown`；Kubernetes 上还有 `pods_deleted_total` 的四个原因与 `cluster_api_failures_total` 的三个调用。别的（`calls_total`、`refused_total` 与 `ended_total` 的其他标签）第一次发生时才出现，`increase()` 看不到那第一次，要用 `> 0` 或 `unless … offset` 补上。
- `/metrics`：renderer 的 `idp_browser_renders_total{outcome=...}`（`ok` 或原因码）、`_renders_active`、`_processes`、`_process_starts_total`、`_process_recycles_total`；proxy 的 `idp_browser_proxy_requests_total{decision}`、`_live_renders`，会话的 `_live_sessions`、`_session_windows_opened_total`、`_session_refused_while_closed_total`、`_session_ceilings_total{limit}`（`requests`、`bytes`；没有会话时都是 0）。告警建议：`render_failed` 占比、`not_public` 拒绝突增（页面在探测内网）、`render_busy`、进程换新速度。

## 7. 故障排查

| 现象 | 原因 | 处理 |
|---|---|---|
| renderer 启动失败，`--no-sandbox is refused` | 设了 `IDP_BROWSER_NO_SANDBOX` 没设 `IDP_BROWSER_ISOLATED_BY` | 在 gVisor/Kata 下设 `gvisor` 或 `kata`；否则别开 `NO_SANDBOX` |
| `/readyz` 503 | Chromium 路径不对，或代理的管理口不通 | 看响应正文；`kubectl -n idp-browser get endpoints idp-browser-proxy`；NetworkPolicy 要放 3129 |
| 每个渲染都是 `render_failed`："the egress proxy is not available" | 管理口的密钥两边不同，或代理没起 | 对比两个 Pod 里 `admin.key`；看代理日志 |
| 渲染 `render_failed`，消息 `ERR_PROXY_CONNECTION_FAILED` | 浏览器连不上本次渲染的跳点（本机回环） | Chromium 的 `--host-resolver-rules` 把回环字面量的 `EXCLUDE` 弄丢了；看 `internal/render/flags.go`。Pod 的网络栈里 127.0.0.1 要能用 |
| 渲染 `render_failed`，消息 `ERR_TUNNEL_CONNECTION_FAILED` | 代理拒绝了 CONNECT：看代理的 `egress` 行里 `reason` | `not_public`：目标是私网/元数据，或名字解析出一个私网答案；`port`：端口不在列表；`unresolved`：代理的 DNS 解析不出 |
| 渲染 `not_allowed` 但 URL 看着是公网的 | 名字解析出了私网地址（含混合答案），或重定向到了私网 | 代理日志里该主机 `not_public`；这是设计，不要放开 |
| `render_failed`，消息 `the address is a file, not a web page` | 地址返回的是 PDF、压缩包等文件，Chromium 要下载它，而下载被禁 | 设计如此；文件由 idp-web 自己的 PDF 读取处理，不该转给渲染池 |
| `render_timeout` 很多 | 页面一直不 load；跨境慢；`timeoutMs` 太小 | idp-web 传更大的 `timeoutMs`（上限 60 s）；看代理 `ms`；国内跨境见计划第 9 节 |
| `blocked_by_site` | 验证码、反爬、或 Akamai/Imperva 的"无权限"页（HTTP 200） | 如实报告，不重试，不绕过。信号清单见 ADR D4（S1 到 S5）。误报：看日志 `blocked by site` 的 `signal` |
| `render_busy` | 所有浏览器都在渲染 | 调高 `IDP_BROWSER_POOL`（每个约 1 GiB）或副本数；`IDP_BROWSER_QUEUE_WAIT_MS` |
| 内存涨、Pod 被杀 | 浏览器进程累积 | 看 `_process_recycles_total`；调低 `RECYCLE_AFTER` 或 `RECYCLE_MEMORY_MB`；Pod 内存上限要大于 `POOL × RENDER_MEMORY_MB` |
| 401 `unauthorized`，日志 `caller assertion refused` | 见 `why`：`signed with a key this server does not hold`（密钥对不上）、`made for ...`（受众与 idp-web 配的不是逐字相同）、`expired`（两边时钟差超过 30 秒）、`made for another request`（idp-web 签的不是它发的那个请求体）、`presented before`（重放） | 对照 idp-web 的私钥与 ConfigMap 的公钥；受众逐字比较 |
| 渲染页面里图片或脚本缺 | 页面超出了预算：响应里 `limit` 是 `requests`、`bytes` 或 `response` | 预算是有意的；确需更大，调代理的上限 |
| gVisor 下 Chromium 起不来 | 见平台 `deploy/kubernetes/RUNBOOK.md` 的 gVisor 条目（平台 `systrap`/`kvm`） | 同那里 |
| `make test-browser` 找不到镜像 | Docker 拉不动 Chromium 基础镜像 | 第 4 节：crane 经镜像站 |
| `make test-browser` 里 Chromium 起不来："No usable sandbox" | 容器的 seccomp 档拦了用户命名空间 | `Makefile` 里已有 `seccomp=unconfined`；在别的容器环境里要同样放开，或用 gVisor 加 `IDP_BROWSER_TEST_NO_SANDBOX=gvisor` |

会话 Pod（看它的日志：一条消息一行，`path`、`code`、`ms`，没有地址）：

| 现象 | 原因与办法 |
|---|---|
| 退出码 1，`the pod is not clean`，`… is not empty: N entries are left in it` 或没有这个目录 | `_WRITABLE_DIRS` 里有东西，或目录不存在（名字写错）。里面是 `claimed`：这个 Pod 已经有过它的会话，删掉 Pod。compose 里容器重新启动时 tmpfs 应当是新的；是普通卷就换成 tmpfs。Kubernetes 上容器在同一个 Pod 里重启就是这样，等着就行：管理服务会删掉它 |
| 退出码 1，`… can be written to and is not among the directories that are named` | 容器里有一处可写的挂载不在 `_WRITABLE_DIRS` 里，报错开头是它的路径与文件系统。是自己（或注入 sidecar 的东西）给 Pod 加的卷：改成只读，或写进 `_WRITABLE_DIRS`。是 `/dev/shm`：清单里那个 `emptyDir` 没了，补回来。是运行时自己挂的：不要写进去了事，把那一行 `/proc/self/mountinfo` 记下来报给开发。有几种在别处是正常的，这里也不收（没有试过，照这些运行时已知的挂法写的）：lxcfs 盖在 `/proc` 几个文件上的 FUSE；CRI-O 的 `/run/secrets`，与它在只读根之下挂在 `/run` 的 tmpfs；cgroup v1 的 `/sys/fs/cgroup` 是可写的 tmpfs。这样的节点上会话 Pod 起不来，换节点或改运行时的设置 |
| 退出码 1，`the root of the container can be written to: it has to be read-only` | 少了 `readOnlyRootFilesystem: true`（compose：`read_only: true`） |
| 退出码 2 | 设置不对，stderr 说是哪一个 |
| 每个 https 网站都是 `robots_unreachable` | Pod 自己取 `robots.txt`：先看代理的审计里有没有这个主机，再看是不是窗口没开（`window_closed`） |
| `not_allowed`，`detail` 是 `not_public`、`denied_host`、`unresolved`、`port` | 代理拒绝了这个主机，原因是代理的 |
| `already_claimed` | 有别人先认领了它：查是不是有两个管理服务 |
| `session_ended`，`ended: memory` | 页面太重；一个会话里翻过的页面的内存加在一起算 |
| `page_stuck` | 页面的脚本或布局不停；会话还在，去别的页面或结束它 |
| `session_ended`，`ended: browser_failed` | 浏览器、页面的进程或标签页没了 |
| 应答里有 `requestsRefused` | 页面要的请求超过 300 个，多的没有发 |
| `load_failed`，`detail: ERR_TUNNEL_CONNECTION_FAILED` | 代理没给隧道：窗口关着、预算用完或源站没应答，看代理的审计 |

会话管理服务（看 `audit` 行的 `reason`，与它前面那行 `a call failed` 的 `why`）：

| 现象 | 原因与办法 |
|---|---|
| 启动失败，退出码 2，`… is required, and not both` | `PODS` 与 `KUBE_NAMESPACE` 要恰好设一个 |
| 启动失败，退出码 2，`not in a cluster: …` 或 `open /var/run/secrets/kubernetes.io/serviceaccount/token: no such file or directory` | 设了 `KUBE_NAMESPACE` 而不在集群里，或 Pod 没有挂令牌：`sessions.yaml` 的 Pod 里要有 `automountServiceAccountToken: true` |
| `/readyz` 503，`not ready: the session pods that were there before this start are not all deleted yet` | 刚启动时正常，几秒就过。不过去：有一个删不掉，看日志 `a session pod was not deleted` 的 `name` 与 `err`；`the pod … is still there` 是接口收下了删除而 Pod 没有在终止 |
| `/readyz` 503，`not ready: the cluster API does not answer, or refuses: there are no new sessions` | 看日志 `the session pods cannot be listed` 或 `a session pod was not deleted` 的 `err`，对照下面三行。会自己再试，修好之后至多 30 秒恢复 |
| `/readyz` 503，`not ready: the egress proxy's admin port does not answer` | 代理没起（少了 Secret `idp-browser-proxy-session-admin-key` 就停在 `ContainerCreating`），或 3129 不通。集群接口的两条先判，它们过了才轮到这一条 |
| `err` 是 `to list pods: the API answers 403 Forbidden`（或 `to delete pods: …`、`to get pods: …`） | 权限不够：命名空间 `idp-browser-sessions` 里的 Role 与 RoleBinding `idp-browser-sessions` 没应用、改过，或指的不是 `idp-browser` 里的那个服务账号。用 2.1 的 `kubectl auth can-i` 查。`401 Unauthorized` 是令牌不被接受 |
| `err` 是 `to list pods: Get "https://…": context deadline exceeded`（或 `i/o timeout`、`connection refused`） | 到不了接口服务器：`sessions-egress` 里还是占位的 `203.0.113.20/32`、写的是 ClusterIP，或控制面换了地址、端口。按 2.1 重新查 |
| `err` 是 `more session pods than one answer of the cluster API holds` | 会话 Pod 超过 200 个：调小副本数 |
| `pods_not_ready` 一直不为 0，会话 Pod 总是不就绪 | `kubectl -n idp-browser-sessions get pods`、`describe pod`、`logs --previous`（180 秒后会被删掉，要看就快）。`ContainerCreating`：少了 ConfigMap `idp-browser-session-manager-key`，节点上没有 RuntimeClass 说的那个运行时，或还在拉镜像（比 180 秒长就调大 `KUBE_NOT_READY_S`）。退出码 1、2：看上一张表 |
| 会话 Pod 比副本数少，或一个也没有 | 建的时候就被拒了，`kubectl -n idp-browser-sessions get events` 说为什么。`exceeded quota: idp-browser-sessions`：改了副本数或资源没有改配额，或 RuntimeClass 有 `overhead`，按 2.1 的表算（`describe quota` 看用了多少）。`RuntimeClass … not found`：集群里没有 `settings.yaml` 写的那个 |
| `pods{state="silent"}` 不为 0 | Pod 就绪（kubelet 的探测不受网络策略管）而管理服务问不到：看 `sessions-egress`、`session-ingress` 两条策略与 8591，两边 Pod 的 `app.kubernetes.io/component` 标签，`KUBE_PORT` 与会话 Pod 监听的端口 |
| 每次认领都失败，Pod 一个个被删（`claims_total{outcome="failed"}` 与 `pods_deleted_total{reason="used"}` 一起涨） | 看日志 `a session pod was not claimed` 的 `err`。是 `a refusal it has no reason for`，而会话 Pod 的日志里 `code` 是 `bad_signature`：`manager.key` 与 `manager.pub` 不是一对，或换了一边没换另一边。用 `openssl pkey -in manager.key -pubout` 与 ConfigMap 里的比 |
| 每次调用都是 403，日志 `caller assertion refused` | 看 `reason`：密钥不是网关的、受众与登记的地址不是逐字相同、两边的钟差太多、同一个断言来了两次 |
| `tenant_disabled` | 租户文件里没有打开它；改了文件要重启（所有会话结束，配额清零） |
| 一直是 `capacity` | 看 `why`。`the tenant has as many sessions as it may`：租户同时的会话满了。`no fresh pod`：看 `pods{state}`，没有 `fresh` 的就看会话 Pod 的日志（退出码 1：目录不空），有 `fresh` 的就是那个 Pod 的身份已经用过，它没有重启。Kubernetes 上还可能是管理服务不就绪（见上面几行），或会话都占着：调高副本数与配额。`no pod took the claim`：看前面的 `a session pod was not claimed`。`too little is left of the time of the call`：Pod 或代理答得太慢，看 `ms` |
| `already_claimed_total` 有增加 | 有第二个管理服务在用同一批 Pod：只留一个 |
| `unavailable` | 代理的管理口不通，或会话的管理密钥两边不同：`why` 里有代理的答复，`unauthorized` 是密钥（这样的不会当成会话结束，`browser_navigate` 也不会因此新开一个） |
| `pod_failed` | Pod 没有按时答、答的不对：`why` 说是哪一条消息、怎么不对；再看那个 Pod 的日志。`a page with an address outside the confirmed site`：Pod 说它在成员没确认过的网站上，当成被攻破了处理 |
| 会话无故 `session_ended`，`session ended` 那一行的 `why` 是 `pod_gone` | 会话的 Pod 没了：`kubectl -n idp-browser-sessions get events` 看是被驱逐、被删，还是节点没了。升级会话 Pod 的 Deployment 时是正常的 |
| `session ended` 的 `why` 是 `stranger` | Pod 在会话中途自报了别的身份：当成被攻破了看。会话已经先结束，Pod 已经删掉 |
| 会话无故 `session_ended`，`why` 是 `no window: no_such_session` | 代理重启过，会话的登记都没了 |
| 会话无故 `session_ended`，`why` 是 `no window: limit_session_bytes` 等 | 这个会话的总量用完了（300 MiB、5,000 条） |
| `forms_disabled` | 租户没有 `forms: true`（3.1） |
| 网页上明明有表单，答 `form_scripted`、`form_unsupported`、`form_charset`、`form_insecure`、`off_site`、`form_captcha`、`form_refused` 或 `form_too_long` | 不是故障：这个表单不能替人填（README 的原因码表、ADR D44）。没有一样东西发出去，成员可以自己去填 |
| `form_needs_own_session` | 这个会话到过两个网站。让智能体用 `browser_open` 在新会话里打开有表单的网站 |
| `session_ending` | 会话剩下不到 16 分钟，成员来不及确认：开新的会话 |
| `sent_unknown` | 放出去了，没有见到网站的回答。**不要让人再发一次**，先向网站问到没到。审计行的 `content` 相同的就是同一份内容 |
| 提交之后跟随、后退、滚动都答 `after_form` | 设计如此（ADR D46）：用 `browser_navigate` 或新会话接着读 |
| 提交之后去别的网站答 `capacity` | 要另一个会话 Pod，而没有空的：多加几个（3.1） |
| `quota_exceeded`，而成员说没用几次 | 打不开的地址也算一个会话；每个会话开着 300 MiB 上限，代理说不出用量的按上限算（日志 `the proxy does not say what a session used`） |

### 7.1 用真实网页冒烟：`make smoke-real`

CA 根证书、真实 TLS、真实站点的行为，测试里的自签名源站验证不了。`make smoke-real URL=https://…/ [CHROMIUM_IMAGE=…]`（`deploy/smoke-real.sh`）：构建两个镜像（离线，同 `make test-browser`，Chromium 基础镜像要已在 Docker 里），在两个临时 Docker 网络上启动代理（能出网）和渲染器（只在内部网络，只到得了代理），生成一次性的 P-256 密钥（调用者 `idp-web`）和管理口密钥，**按 idp-web 将会用的方式**签一个请求（`internal/caller`）从第三个容器发出，打印渲染的 HTTP 状态、`finalUrl`、页面状态、标题、`requests`、`blocked`、`bytes`、`ms`、`settled`、可见文字的前 300 个字符（或原因码），再打印代理审计的汇总（主机、决定、原因、次数、字节），并检验内部网络确实没有别的出路。结束时删掉容器、网络、密钥目录和它构建的镜像（`KEEP_IMAGES=1` 留下镜像）。用法：新环境第一次部署前、升级 Chromium 之后、怀疑某个站点读不了的时候。注意：页面请求数超过 300 的站点（改前国家统计局首页 442 个、15.9 MB，现在默认不取图片、媒体、字体：23 个请求、0.5 MB）会触到请求预算（响应里 `limit: requests`），正文仍在；要放宽就调代理与渲染器的 `MAX_REQUESTS`。

## 8. 安全边界（运维要知道的）

- **渲染器不做策略，代理做**：页面能发出的每个请求（主页面、子资源、重定向、WebSocket、`<img>`、`<iframe>`）都经代理，代理按 idp-web 的地址规则逐个检查，只拨检查过的地址；NetworkPolicy 在集群这一层再拦一次。
- **代理看不见 TLS 里面**：它数的是"请求"= CONNECT 隧道与明文请求。一条 HTTP/2 连接里的上千个请求它数不到；那一部分由渲染器自己用 CDP 数（页面的请求，超过预算就在浏览器里拒绝），其余由字节预算兜底。跨站 iframe 的子请求不经渲染器的计数（Chromium 的站点隔离保持开启），只受代理的计数与字节预算约束。
- **每次渲染一个全新的浏览器上下文**：没有 Cookie、缓存、存储，渲染完销毁；一个进程同一时刻只渲染一页。**任何不正常结束（超时、崩溃、内存、预算以外的失败）之后，那个浏览器进程连同子进程被杀、配置目录被删**，下一次渲染起新的。
- **不绕过反爬、不处理登录**：遇到验证码或"无权限"页如实报 `blocked_by_site`。
- **集群接口的凭据只有一份**，在会话管理服务的 Pod 里（服务账号 `idp-browser-sessions`）；渲染器、代理、会话 Pod 都没有令牌。拿到它的人能列出、读、删命名空间 `idp-browser-sessions` 里的 Pod：最坏是断掉所有浏览会话、让新的开不出来。它不能建 Pod、不能进容器执行、读不到任何 Secret，也碰不到别的命名空间；那个命名空间里的 Pod 也没有秘密可读，只有一把公钥。所以**不要往 `idp-browser-sessions` 里放别的东西**：放进去的 Pod 它也能读、能删。
- **管理服务手里比这份凭据更值钱的是两把密钥**：`session-admin.key`（在代理上登记会话、开窗口，等于能经代理出网）与 `manager.key`（给会话 Pod 下命令）。泄露了按 2.1 换。
- **会话 Pod 当成随时会被攻破的**：里面跑的是任何人写的网页。它没有 Secret、没有令牌、没有 DNS，出口只有代理的 3128，入口只有管理服务；用过一次就删。策略是叠加的：在这两个命名空间里再加一条放宽的 NetworkPolicy，上面这些就不成立了。
