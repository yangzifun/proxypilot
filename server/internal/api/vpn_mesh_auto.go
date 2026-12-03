package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yzfn/proxypilot/server/internal/vpn"
)

// meshTLSArg 返回组网客户端的 TLS 参数：有平台 CA 时用 -ca 校验证书，
// 否则才回退 -insecure（仅在未配置 CA 且显式关闭校验时）。
func meshTLSArg(verify bool, caPEM string) string {
	if verify && strings.TrimSpace(caPEM) != "" {
		return "-ca /etc/proxypilot/mesh/ca.crt"
	}
	return "-insecure"
}

// meshAutoRepairHook 便于测试 cron 选择逻辑，不触发真实 signer/agent。
var meshAutoRepairHook = func(h *handlers, ctx context.Context, srv *agentServer) {
	h.autoMeshTask(ctx, srv)
}

const (
	meshFreshMs        = int64(60 * 1000)
	meshTaskCooldownMs = int64(5 * 60 * 1000)
	meshRepairGateMs   = int64(5 * 60 * 1000)
)

// meshMemberNeedsRepair 决定是否自动重装 mesh 客户端。
// - up 且 last_seen 新鲜：跳过；
// - 有 pending/sent auto-mesh 任务：跳过（无论成员状态）；
// - pending 成员但任务已结束时仍可重试；
// - down / 无 last_seen / 过期：允许；
// - 最近 auto-mesh 任务在冷却窗口内：跳过（force 手工重下发可绕过）。
func meshMemberNeedsRepair(exists bool, state string, lastSeen, now int64, pendingTask bool, lastTaskAt int64, force bool) bool {
	if pendingTask {
		return false
	}
	if !force {
		if exists && strings.EqualFold(strings.TrimSpace(state), "up") && lastSeen > 0 && now-lastSeen <= meshFreshMs {
			return false
		}
		if lastTaskAt > 0 && now-lastTaskAt < meshTaskCooldownMs {
			return false
		}
	}
	return true
}

// autoMeshTask 在 Agent 轮询时自动为新服务器下发组网客户端（无需手工部署）。
func (h *handlers) autoMeshTask(ctx context.Context, srv *agentServer) {
	h.autoMeshTaskForce(ctx, srv, false)
}

// autoMeshTaskForce 下发组网客户端；force=true 时对已登记成员也重新下发（手工修复）。
func (h *handlers) autoMeshTaskForce(ctx context.Context, srv *agentServer, force bool) {
	if srv == nil || strings.TrimSpace(h.settingValue(ctx, settingAgentMeshEnabled)) != "1" {
		return
	}
	now := time.Now().UnixMilli()

	// 1) 成员当前状态：up 只由 mesh 心跳产生，不能作为“已安装成功”的依据。
	exists := true
	var state string
	var lastSeen int64
	err := h.db.QueryRowContext(ctx,
		`SELECT state, COALESCE(last_seen,0) FROM vpn_mesh_nodes WHERE server_id = ? LIMIT 1`, srv.ID).
		Scan(&state, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return
	}

	// 2) pending/sent 的 auto-mesh 任务：不重复排队。
	var pendingTask int64
	_ = h.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agent_tasks
		  WHERE server_id = ? AND status IN ('pending','sent')
		    AND (actor = 'auto-mesh' OR payload LIKE '%pp-mesh-client%')`, srv.ID).Scan(&pendingTask)

	// 3) 最近一次 auto-mesh 任务（成功/失败都参与冷却，避免每轮 Agent 轮询刷任务）。
	var lastTaskAt int64
	_ = h.db.QueryRowContext(ctx,
		`SELECT COALESCE(created_at,0) FROM agent_tasks
		  WHERE server_id = ? AND actor = 'auto-mesh' ORDER BY id DESC LIMIT 1`, srv.ID).Scan(&lastTaskAt)

	if !meshMemberNeedsRepair(exists, state, lastSeen, now, pendingTask > 0, lastTaskAt, force) {
		return
	}

	// 4) 分配/复用固定 mesh IP（已有登记地址永不重分配）。
	ip, err := h.mountMeshIP(ctx, srv.ID)
	if err != nil || ip == "" {
		h.log.Warn("分配组网地址失败", "server", srv.ID, "err", err)
		return
	}
	signer, err := h.vpnSigner(ctx)
	if err != nil {
		return
	}
	ttl := 8760 * time.Hour
	token, err := signer.Issue(vpn.Claims{
		Subject: fmt.Sprintf("mesh:%d", srv.ID), NodeID: srv.ID, IPv4: ip, Network: "mesh",
	}, ttl)
	if err != nil {
		return
	}

	endpoints := meshEndpoints(h.settingValue(ctx, settingAgentMeshCenter))
	tlsArg := "-insecure"
	caBlock := ""
	if h.settingBool(ctx, settingAgentMeshTLSVerify, true) {
		if ca, cerr := h.vpnCA(ctx); cerr == nil && len(ca.CertPEM) > 0 {
			caB64 := base64.StdEncoding.EncodeToString(ca.CertPEM)
			caBlock = "printf '%s' " + caB64 + " | base64 -d > /etc/proxypilot/mesh/ca.crt\n" +
				"chmod 600 /etc/proxypilot/mesh/ca.crt\n"
			tlsArg = meshTLSArg(true, string(ca.CertPEM))
		} else {
			h.log.Warn("组网客户端未取得平台 CA，暂不能启用 TLS 校验（本次仍使用 -insecure）", "server", srv.ID)
		}
	} else {
		h.log.Warn("agent_mesh_tls_verify=0：组网客户端使用 -insecure（不推荐）", "server", srv.ID)
	}
	unit := fmt.Sprintf(`[Unit]
Description=ProxyPilot mesh client
After=network-online.target
[Service]
Type=simple
ExecStart=/bin/sh -c "exec /opt/proxypilot/mesh/pp-mesh-client -mesh-token \"$(cat /etc/proxypilot/mesh.token)\" -mesh-ip %s -mesh-cidr 10.99.0.0/16 -mesh-tun ppmesh0 -mesh-endpoint %s -mesh-sni vpncenter.yzfn.top %s"
Restart=always
RestartSec=3
[Install]
WantedBy=multi-user.target`, ip, endpoints, tlsArg)
	script := fmt.Sprintf(`set -e
mkdir -p /opt/proxypilot/mesh /etc/proxypilot /etc/proxypilot/mesh
curl -fsSL https://proxypilot.yangzifun.org/agent-dist/pp-mesh-client -o /tmp/pp-mesh-client.new
chmod 755 /tmp/pp-mesh-client.new
mv -f /tmp/pp-mesh-client.new /opt/proxypilot/mesh/pp-mesh-client
printf '%%s' %s > /etc/proxypilot/mesh.token
chmod 600 /etc/proxypilot/mesh.token
%s
cat > /etc/systemd/system/pp-mesh-client.service <<'UNIT'
%s
UNIT
systemctl daemon-reload
systemctl reset-failed pp-mesh-client 2>/dev/null || true
systemctl enable pp-mesh-client
systemctl restart pp-mesh-client
sleep 2
systemctl is-active pp-mesh-client`, token, caBlock, unit)

	payload := map[string]any{
		"command":       script,
		"timeout":       90,
		"system_action": systemActionVPNApply,
		"service":       "pp-mesh-client",
	}
	if _, _, msg := h.agentQueueTask(ctx, srv, "exec", 0, payload, "auto-mesh"); msg != "" {
		h.log.Warn("自动组网任务入队失败", "server", srv.ID, "err", msg)
		_, _ = h.db.ExecContext(ctx,
			`UPDATE vpn_mesh_nodes SET state = 'down', updated_at = ? WHERE server_id = ?`, nowMillis(), srv.ID)
		return
	}
	// 只有 mesh 心跳能写 up；注册/重下发一律 pending（或 down，若后续失败）。
	_, _ = h.db.ExecContext(ctx,
		`INSERT INTO vpn_mesh_nodes (server_id, mesh_ip4, domain, state, transport, rtt_ms, last_seen, updated_at)
		 VALUES (?, ?, 'vpncenter.yzfn.top', 'pending', 'masque', 0, 0, ?)
		 ON DUPLICATE KEY UPDATE mesh_ip4 = VALUES(mesh_ip4), domain = VALUES(domain),
		                         state = 'pending', rtt_ms = 0, last_seen = 0, updated_at = VALUES(updated_at)`,
		srv.ID, ip, nowMillis())
}

// cronMeshRepair 每 5 分钟巡检在线节点：无成员/down/pending 超时/last_seen 过期则自动重装。
func (h *handlers) cronMeshRepair(ctx context.Context, now int64) {
	if strings.TrimSpace(h.settingValue(ctx, settingAgentMeshEnabled)) != "1" {
		return
	}
	last := int64(intOrJS(h.getSetting(ctx, "agent_mesh_repair_at", "0"), 0, 0, 1<<60))
	if now-last < meshRepairGateMs {
		return
	}
	_ = h.putSetting(ctx, "agent_mesh_repair_at", itoa64(now))
	h.invalidateSettings()

	rows, err := h.db.QueryContext(ctx,
		`SELECT s.id, s.name, COALESCE(m.state,''), COALESCE(m.last_seen,0), COALESCE(m.mesh_ip4,'')
		   FROM servers s
		   LEFT JOIN vpn_mesh_nodes m ON m.server_id = s.id
		  WHERE s.enabled = 1 AND s.link_mode <> 'local'
		    AND COALESCE(s.last_status,'') = 'online'
		  ORDER BY s.id LIMIT 500`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id       int64
			name     string
			state    string
			lastSeen int64
			ip       string
		)
		if rows.Scan(&id, &name, &state, &lastSeen, &ip) != nil {
			continue
		}
		if ip != "" && strings.EqualFold(state, "up") && lastSeen > 0 && now-lastSeen <= meshFreshMs {
			continue
		}
		// autoMeshTask 内部还有任务去重/冷却，避免重复排队。
		meshAutoRepairHook(h, ctx, &agentServer{ID: id, Name: name})
	}
}
