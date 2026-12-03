# ProxyPilot 1.6.34 发布说明（组网状态可视化、自检与发布集成）

日期：2026-12-03
版本：面板 V1.6.34 / Agent 1.4.2 / VPN 与组网客户端 1.4.1 / 隧道节点 1.0.1

## 本版内容

### 1. 组网客户端状态可视化

迁移 `0067_vpn_mesh_client_status`：

- `vpn_mesh_nodes` 新增：
  - `client_version`
  - `last_handshake_at`
  - `last_error`

mesh 心跳：

- 客户端上报 `version`；
- 每次心跳更新最近握手时间、最近错误；
- 首次心跳补登成员时同样写入；
- `/api/admin/vpn/mesh` 返回上述字段。

管理后台组网页面新增：

- 客户端版本（旧客户端空值时回退 Agent 版本）；
- 最近握手时间；
- 隧道状态（up/down/pending）；
- 最近错误。

### 2. 组网证书自检

- 每 6 小时检查 `/etc/proxypilot/mesh/tls/cert.pem`：
  - PEM 可解析；
  - 证书链包含中间证书；
  - 证书域名与 `vpncenter.yzfn.top` 一致；
  - 使用系统根证书校验，平台内部 CA 作为存量兼容回退；
  - 失败写 `notification_logs(kind=mesh_selfcheck, status=failed)` 与告警日志，不重启 mesh。
- 新增手动接口：
  - `POST /api/admin/vpn/mesh/selfcheck`

修复了第一版自检把平台 ACME 证书错误地只拿内部 CA 校验的问题；线上自检现为 `ok=true`，证书链 4 张。

### 3. 发布产物集成

`scripts/build-release.ps1` 现在会构建并打包：

- `pp-tunnel-node-1.0.1-linux-amd64`
- `pp-tunnel-node-1.0.1-linux-arm64`
- `pp-mesh-client-1.4.1-linux-amd64`
- `pp-mesh-client-1.4.1-linux-arm64`

同时同步到 `dist-release/agent-dist`：

- 带版本号文件；
- 兼容旧下载地址的无版本号文件：
  - `pp-tunnel-node`
  - `pp-mesh-client`

不再依赖手工替换二进制。

## 当前组网状态

- 16 台节点中 **13 台 mesh up**；
- 已恢复：
  - 新加坡1（此前数据面无流量）；
  - 韩国2、曼谷2、新加坡2（新机器自动加入）；
  - 其余既有节点。
- 仍 down：
  - 台北；
  - 香港3。

台北/香港3 的客户端、证书、token、unit、MTU 均正常，节点侧 UDP 443 抓包可见发往组网中心的出包但无回包；中心侧香港3 可见请求与回包记录，但节点未收到。判断为节点公网回程 UDP 443 被运营商/CGNAT/上游过滤，属于网络路径问题，不是面板配置问题。

后续可选方案：

- 为这两台增加备用 UDP 端口/中继；
- 评估 IPv6 组网入口；
- 走 Cloudflare Tunnel/WARP 回源。

## 验证

- 面板 healthz V1.6.34；
- 迁移 0067 已应用；
- 组网 API 返回 client_version / last_handshake_at / last_error；
- 手动自检 `success=true`；
- 前端构建成功，render-check 38/0；
- 全量发布 dist-release 23 个文件，包含隧道节点/组网客户端；
- 组网中心 `pp-tunnel-node` active；
- server 测试全绿。

## 说明

- 旧客户端（1.1）暂未上报版本，界面回退显示 Agent 版本；
- 新客户端安装后会上报 `1.4.1`；
- 台北/香港3 需要网络侧配合，面板侧无更多可自动修复项。