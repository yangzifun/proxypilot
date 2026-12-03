# ProxyPilot 1.6.32 发布说明（自建组网自动加入与掉线恢复）

日期：2026-12-03
版本：面板 V1.6.32 / Agent 1.4.2 / VPN 客户端 1.4.1

## 现场问题

1. 新服务器安装 Agent 后不会自动加入自建组网：
   - 韩国2、曼谷2、新加坡2 的 `vpn_mesh_nodes` 已存在，但 `state=down`、`last_seen=0`；
   - Agent 在线，组网客户端未启动。

2. 已组网机器会掉组网：
   - 台北、香港3、新加坡1 等节点曾在线，但组网状态变为 down；
   - 没有自动重新安装/重启组网客户端。

## 根因

1. `autoMeshTask` 只用成员表是否存在判断“已加入”：
   - 安装任务失败或客户端未启动时，成员行仍存在；
   - 后续轮询永久跳过，不会重试。

2. `autoMeshTaskForce` 在任务真正成功前就把成员写成 `state=up`：
   - 出现“面板 up、实际客户端未连接”的假在线。

3. 自动组网脚本只创建了 `/etc/proxypilot`，没有创建 `/etc/proxypilot/mesh`：
   - 写 `ca.crt` 时报 `Directory nonexistent`；
   - 新节点首次安装必失败。

4. 组网中心证书已切换为平台 ACME 通配证书，但本地 mesh 证书只写了叶子证书，没有证书链：
   - 新节点/续期后的客户端报
     `x509: certificate signed by unknown authority`。

5. 当前 `pp-mesh-client` 数据面使用私有 `/tunnel` 协议，但组网中心原 `pp-masque-node` 只提供 MASQUE：
   - 鉴权成功，随后 `建立隧道流失败：X-VPN-Auth="" status=404`。

6. 没有组网客户端健康巡检，客户端崩溃/证书更新后不会自动恢复。

## 修复

- `autoMeshTask` 改为：
  - 成员 `up` 且 `last_seen` 新鲜才跳过；
  - `pending` 任务存在时跳过；
  - down / `last_seen=0` / 过期允许自动重装；
  - 5 分钟冷却，避免刷任务；
  - 固定 `mesh_ip4` 复用。
- 注册/重下发只写 `state=pending`，`up` 只由 mesh 心跳产生；
- 新增 `cronMeshRepair`：每 5 分钟检查在线节点，自动重装无成员/down/过期节点；
- mesh 心跳接口支持 down/up 更新，首次心跳自动补登；
- 自动组网脚本创建 `/etc/proxypilot/mesh`；
- 本地 mesh 证书写入完整证书链；
- 组网中心从 `pp-masque-node` 切换为 `pp-tunnel-node`（同时支持私有 `/tunnel` 与 MASQUE），重新构建并下发 `pp-mesh-client`；
- 更新 mesh 客户端单元，去掉了不兼容的 `-protocol` 参数（当前二进制不支持该参数）。

## 当前状态

- 组网中心：`pp-tunnel-node`，active；
- 16 台服务器中 **11 台 mesh up**；
- 韩国2、曼谷2、新加坡2 已恢复；
- 仍有 3 台 down：
  - 台北；
  - 香港3；
  - 新加坡1。
- 3 台均为 Agent 在线但 mesh 客户端握手/隧道仍异常，需继续按节点排查（网络到 `vpncenter.yzfn.top:443`、TLS 链、客户端日志）。

## 验证

- server 测试全绿；
- 面板 healthz V1.6.32；
- 自动组网脚本目录修复后，新节点可完成安装；
- mesh 心跳 up/down 状态可正确回写；
- cron 自动重装已触发；
- 全量发布 dist-release 更新 V1.6.32。

## 后续

- 继续处理 3 台 down 节点的网络/客户端日志；
- 将 `pp-tunnel-node` 和 `pp-mesh-client` 纳入正式发布产物，避免手工替换；
- 增加组网客户端版本/隧道状态展示；
- 对 mesh 证书链和 CA 信任做定期自检。