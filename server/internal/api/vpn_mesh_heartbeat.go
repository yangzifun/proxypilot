package api

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/yzfn/proxypilot/server/internal/vpn"
)

// meshHeartbeatBody 是组网客户端的可选上报体；老客户端发空 body 也要兼容。
type meshHeartbeatBody struct {
	RTTms     int    `json:"rtt_ms"`
	Transport string `json:"transport"`
	State     string `json:"state"`
	Endpoint  string `json:"endpoint"`
	LastError string `json:"last_error"`
	Version   string `json:"version"`
}

// meshHeartbeatTokenAllowed 只有组网令牌（签发时 Network=mesh）可用于心跳。
func meshHeartbeatTokenAllowed(network string) bool {
	return strings.EqualFold(strings.TrimSpace(network), "mesh")
}

// POST /api/vpn/mesh/heartbeat — 组网客户端上报存活、RTT 与数据面状态（Bearer 组网 JWT）。
func (h *handlers) vpnMeshHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(raw, "Bearer ") {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	signer, err := h.vpnSigner(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "签名密钥不可用")
		return
	}
	claims, err := vpn.Verify(strings.TrimSpace(strings.TrimPrefix(raw, "Bearer ")), func(kid string) (ed25519.PublicKey, error) {
		if kid != signer.Kid() {
			return nil, errors.New("unknown kid")
		}
		return signer.PublicKey(), nil
	}, time.Now())
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}
	// 审计低-05：组网心跳只接受「组网令牌」（签发时 Network=mesh）。
	// VPN 连接令牌（Network=default）与组网令牌共用同一个签名器，若不区分，
	// 普通 VPN 用户令牌就能伪造/污染 vpn_mesh_nodes 状态。
	// 已部署节点的组网令牌一直带 Network=mesh，因此本校验不影响存量节点。
	if !meshHeartbeatTokenAllowed(claims.Network) {
		writeError(w, http.StatusForbidden, "非组网令牌")
		return
	}

	var body meshHeartbeatBody
	if r.Body != nil {
		// 解析失败按老客户端处理（空 body / 非 JSON 都不影响存活上报）。
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	}
	rtt := body.RTTms
	if rtt < 0 {
		rtt = 0
	}
	if rtt > 60000 {
		rtt = 60000
	}
	state := meshHeartbeatState(body.State)
	transport := strings.TrimSpace(body.Transport)
	if transport == "" {
		transport = "masque"
	}
	if len(transport) > 16 {
		transport = transport[:16]
	}
	clientVersion := normalizeMeshClientVersion(body.Version)
	lastError := normalizeMeshClientError(body.LastError)

	ip := strings.TrimSpace(claims.IPv4)
	now := time.Now().UnixMilli()

	update := func(where string, key any) (int64, error) {
		res, err := h.db.ExecContext(r.Context(),
			`UPDATE vpn_mesh_nodes SET state = ?, last_seen = ?, updated_at = ?, rtt_ms = ?, transport = ?,
			        client_version = COALESCE(NULLIF(?, ''), client_version),
			        last_handshake_at = ?, last_error = ?
			  WHERE `+where, state, now, now, rtt, transport, clientVersion, now, lastError, key)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return n, nil
	}

	// 1) 优先按令牌中的组网 IP 匹配（节点实际使用的地址）。
	n := int64(0)
	if ip != "" {
		n, err = update("mesh_ip4 = ?", ip)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新失败")
			return
		}
	}
	// 2) IP 漂移时退回按 server_id 匹配（仅在成员尚未登记 IP 时纠正地址，
	//    避免旧令牌里的错误 node 声明把别人的登记地址改掉）。
	if n == 0 && claims.NodeID > 0 {
		n, err = update("server_id = ?", claims.NodeID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "更新失败")
			return
		}
		if n > 0 && ip != "" {
			_, _ = h.db.ExecContext(r.Context(),
				`UPDATE vpn_mesh_nodes SET mesh_ip4 = ? WHERE server_id = ? AND mesh_ip4 = ''`, ip, claims.NodeID)
		}
	}

	// 3) 老成员不存在时自动补登，避免"心跳一直 404、面板永远 down"。
	if n == 0 && claims.NodeID > 0 && ip != "" {
		// 审计低-05：补登前确认 NodeID 确实是存在的服务器，避免把任意 ID 注入组网表。
		var serverExists int
		if err := h.db.QueryRowContext(r.Context(),
			`SELECT COUNT(*) FROM servers WHERE id = ?`, claims.NodeID).Scan(&serverExists); err != nil {
			writeError(w, http.StatusInternalServerError, "校验服务器失败")
			return
		}
		if serverExists == 0 {
			writeError(w, http.StatusNotFound, "组网成员不存在")
			return
		}
		domain := ""
		if s, serr := h.vpnStore().LoadSettings(r.Context()); serr == nil {
			domain = s.ServerMeshDomain
		}
		_, err = h.db.ExecContext(r.Context(),
			`INSERT INTO vpn_mesh_nodes (server_id, mesh_ip4, domain, state, transport, rtt_ms, last_seen, updated_at,
			                           client_version, last_handshake_at, last_error)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON DUPLICATE KEY UPDATE mesh_ip4 = VALUES(mesh_ip4), domain = VALUES(domain), state = VALUES(state),
			                         transport = VALUES(transport), rtt_ms = VALUES(rtt_ms),
			                         last_seen = VALUES(last_seen), updated_at = VALUES(updated_at),
			                         client_version = COALESCE(NULLIF(VALUES(client_version), ''), client_version),
			                         last_handshake_at = VALUES(last_handshake_at), last_error = VALUES(last_error)`,
			claims.NodeID, ip, domain, state, transport, rtt, now, now, clientVersion, now, lastError)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "补登组网成员失败")
			return
		}
		n = 1
	}

	if n == 0 {
		// 令牌既无 IP 也无 server_id：无从判断归属。
		writeError(w, http.StatusNotFound, "组网成员不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "ip": ip, "rtt_ms": rtt, "state": state,
		"version": clientVersion, "last_handshake_at": now, "last_error": lastError,
	})
}

// meshHeartbeatState 只允许客户端明确上报 down 时为 down，其它（含空）按 up。
func meshHeartbeatState(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "down") {
		return "down"
	}
	return "up"
}

func normalizeMeshClientVersion(raw string) string {
	return truncateRunes(strings.TrimSpace(raw), 64)
}

func normalizeMeshClientError(raw string) string {
	return truncateRunes(strings.TrimSpace(raw), 500)
}
