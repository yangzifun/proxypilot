package api

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	meshSelfCheckCertPath = "/etc/proxypilot/mesh/tls/cert.pem"
	meshSelfCheckGateMs   = int64(6 * 3600 * 1000)
)

type meshCertCheckResult struct {
	OK           bool   `json:"ok"`
	Reason       string `json:"reason"`
	Fingerprint  string `json:"fingerprint"`
	Domain       string `json:"domain"`
	CertCount    int    `json:"cert_count"`
	CheckedAt    int64  `json:"checked_at"`
	Notification bool   `json:"notification_logged,omitempty"`
}

// checkMeshCertFile 纯函数：检查本地 mesh 证书链/域名，并验证平台 CA 签发关系。
// 返回结构可直接用于 API；失败不重启 mesh 客户端。
func checkMeshCertFile(path, caPEM, domain string, now int64) meshCertCheckResult {
	res := meshCertCheckResult{Domain: strings.TrimSpace(domain), CheckedAt: now}
	raw, err := os.ReadFile(path)
	if err != nil {
		res.Reason = "读取 mesh 证书失败：" + err.Error()
		return res
	}
	var certs []*x509.Certificate
	rest := raw
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			res.Reason = "解析 mesh 证书失败：" + err.Error()
			return res
		}
		certs = append(certs, cert)
	}
	res.CertCount = len(certs)
	if len(certs) == 0 {
		res.Reason = "mesh 证书文件没有 CERTIFICATE"
		return res
	}
	leaf := certs[0]
	sum := sha256.Sum256(leaf.Raw)
	res.Fingerprint = strings.ToUpper(hex.EncodeToString(sum[:]))

	// mesh 中心已使用平台 ACME 通配证书，必须优先用系统根证书校验；
	// 平台内部 CA 仅作为存量自签证书的兼容回退，不能再单独作为唯一根。
	roots, _ := x509.SystemCertPool()
	if roots == nil {
		roots = x509.NewCertPool()
	}
	if strings.TrimSpace(caPEM) != "" {
		roots.AppendCertsFromPEM([]byte(caPEM))
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: inter,
		CurrentTime:   time.UnixMilli(now),
	}
	if res.Domain != "" {
		opts.DNSName = res.Domain
	}
	if _, err := leaf.Verify(opts); err != nil {
		if res.CertCount < 2 {
			res.Reason = "证书链不完整（仅 1 张）且校验失败：" + err.Error()
		} else {
			res.Reason = "证书链校验失败：" + err.Error()
		}
		return res
	}
	res.OK = true
	return res
}

// meshCertSelfCheck 读取平台 CA/域名，执行本地证书自检；失败只记日志和 notification_logs。
func (h *handlers) meshCertSelfCheck(ctx context.Context) meshCertCheckResult {
	now := nowMillis()
	domain := strings.TrimSpace(h.settingValue(ctx, settingAgentMeshCenter))
	if domain == "" {
		domain = "vpncenter.yzfn.top"
	}
	caPEM := ""
	if ca, err := h.vpnCA(ctx); err == nil && ca != nil {
		caPEM = string(ca.CertPEM)
	}
	res := checkMeshCertFile(meshSelfCheckCertPath, caPEM, domain, now)
	_ = h.putSetting(ctx, "mesh_cert_selfcheck_at", itoa64(now))
	okValue := "0"
	if res.OK {
		okValue = "1"
	}
	_ = h.putSetting(ctx, "mesh_cert_selfcheck_ok", okValue)
	_ = h.putSetting(ctx, "mesh_cert_selfcheck_error", truncateRunes(res.Reason, 500))
	h.invalidateSettings()
	if !res.OK {
		h.writeNotificationLog(ctx, "mesh_selfcheck", "组网证书自检失败", nil, "", "failed", res.Reason)
		if h.log != nil {
			h.log.Warn("组网证书自检失败（不重启 mesh）",
				"path", meshSelfCheckCertPath, "domain", domain, "error", res.Reason)
		}
		res.Notification = true
	}
	return res
}

// cronMeshCertSelfCheck 每 6 小时检查本机 mesh 证书链。
func (h *handlers) cronMeshCertSelfCheck(ctx context.Context, now int64) {
	last := int64(intOrJS(h.getSetting(ctx, "mesh_cert_selfcheck_at", "0"), 0, 0, 1<<60))
	if now-last < meshSelfCheckGateMs {
		return
	}
	h.meshCertSelfCheck(ctx)
}

// POST /api/admin/vpn/mesh/selfcheck（手动触发）
func (h *handlers) vpnMeshSelfCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	res := h.meshCertSelfCheck(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"success": res.OK, "data": res})
}
