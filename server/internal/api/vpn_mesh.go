package api

import (
	"net/http"
	"strings"
	"time"
)

// GET /api/admin/vpn/mesh — 自建组网状态（以组网客户端心跳为准）。
func (h *handlers) vpnAdminMesh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	settings, err := h.vpnStore().LoadSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取设置失败")
		return
	}
	rows, err := h.db.QueryContext(r.Context(),
		`SELECT s.id, s.name, m.mesh_ip4, m.domain, m.state, m.transport, m.rtt_ms, m.last_seen,
		        COALESCE(s.agent_version, ''), COALESCE(s.agent_last_seen, 0), COALESCE(s.last_status,''),
		        COALESCE(m.client_version,''), COALESCE(m.last_handshake_at,0), COALESCE(m.last_error,'')
		   FROM vpn_mesh_nodes m
		   JOIN servers s ON s.id = m.server_id
		  ORDER BY s.id`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "查询组网状态失败")
		return
	}
	defer rows.Close()

	type member struct {
		ID            int64  `json:"id"`
		Name          string `json:"name"`
		MeshIPv4      string `json:"mesh_ip4"`
		Domain        string `json:"domain"`
		State         string `json:"state"`
		Transport     string `json:"transport"`
		RTTms         int    `json:"rtt_ms"`
		LastSeen      int64  `json:"last_seen"`
		AgentVersion  string `json:"agent_version"`
		AgentLastSeen int64  `json:"agent_last_seen"`
		ServerStatus  string `json:"server_status"`
		ClientVersion string `json:"client_version"`
		LastHandshake int64  `json:"last_handshake_at"`
		LastError     string `json:"last_error"`
	}
	now := time.Now().UnixMilli()
	out := make([]member, 0, 32)
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.ID, &m.Name, &m.MeshIPv4, &m.Domain, &m.State, &m.Transport,
			&m.RTTms, &m.LastSeen, &m.AgentVersion, &m.AgentLastSeen, &m.ServerStatus,
			&m.ClientVersion, &m.LastHandshake, &m.LastError); err != nil {
			continue
		}
		m.State = meshDisplayState(m.State, m.LastSeen, m.AgentLastSeen, now, m.ServerStatus)
		out = append(out, m)
	}

	var total int
	_ = h.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM servers WHERE link_mode <> 'local'`).Scan(&total)

	writeJSON(w, http.StatusOK, map[string]any{
		"server": map[string]any{
			"mesh_ip4":    settings.ServerMeshIPv4,
			"mesh_domain": settings.ServerMeshDomain,
			"mesh_cidr4":  settings.MeshCIDR4,
			"transport":   settings.ManagementTransport,
			"fallback":    settings.MasqueFallback,
			"enabled":     settings.Enabled,
		},
		"total_servers": total,
		"joined":        len(out),
		"nodes":         out,
	})
}

// meshDisplayState 根据 mesh 心跳、Agent 心跳/状态计算展示状态：
// Agent 离线时即使 mesh 行还是 up 也展示 down；只有心跳新鲜才可能是 up。
func meshDisplayState(state string, lastSeen, agentLastSeen, now int64, serverStatus string) string {
	agentOffline := strings.EqualFold(strings.TrimSpace(serverStatus), "offline") ||
		agentLastSeen == 0 || now-agentLastSeen > 5*60*1000
	if agentOffline || lastSeen == 0 || now-lastSeen > 60000 {
		return "down"
	}
	if strings.EqualFold(strings.TrimSpace(state), "down") {
		return "down"
	}
	return "up"
}
