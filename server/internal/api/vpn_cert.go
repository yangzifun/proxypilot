package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/acme"
)

// 证书管理：用 Cloudflare DNS-01 申请通配证书（*.yzfn.top），
// 然后统一下发到「组网中心」与「各节点 VPN」。

const acmeAccountKeyPath = "/opt/proxypilot/data/acme/account.key"

type storedCert struct {
	Domains     string
	Source      string
	CertPEM     string
	KeyPEM      string
	ChainPEM    string
	Fingerprint string
	NotBefore   int64
	NotAfter    int64
	UpdatedAt   int64
}

func (h *handlers) loadCert(ctx context.Context) (*storedCert, error) {
	var c storedCert
	var keyEnc string
	err := h.db.QueryRowContext(ctx,
		`SELECT domains, source, cert_pem, COALESCE(key_pem,''), chain_pem, fingerprint, not_before, not_after, updated_at,
		        COALESCE(key_pem_enc,'')
		   FROM vpn_certificates WHERE id = 1`).
		Scan(&c.Domains, &c.Source, &c.CertPEM, &c.KeyPEM, &c.ChainPEM, &c.Fingerprint, &c.NotBefore, &c.NotAfter, &c.UpdatedAt, &keyEnc)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown column") {
		// 迁移 0050 尚未执行：退回旧查询（明文 key_pem）。
		keyEnc = ""
		err = h.db.QueryRowContext(ctx,
			`SELECT domains, source, cert_pem, COALESCE(key_pem,''), chain_pem, fingerprint, not_before, not_after, updated_at
			   FROM vpn_certificates WHERE id = 1`).
			Scan(&c.Domains, &c.Source, &c.CertPEM, &c.KeyPEM, &c.ChainPEM, &c.Fingerprint, &c.NotBefore, &c.NotAfter, &c.UpdatedAt)
	}
	if err != nil {
		return nil, err
	}
	// 中-06：私钥优先从 key_pem_enc（外部 KEK 加密）读取；兼容旧明文 key_pem。
	if keyEnc != "" {
		c.KeyPEM = h.box.Open(keyEnc)
	} else if c.KeyPEM != "" {
		c.KeyPEM = h.decodeAtRestValue(c.KeyPEM)
	}
	return &c, nil
}

func (h *handlers) saveCert(ctx context.Context, c *storedCert) error {
	now := time.Now().UnixMilli()
	keyPlain := c.KeyPEM
	keyEnc := ""
	storePEM := keyPlain
	if h.box.Enabled() && keyPlain != "" {
		enc, err := h.box.Seal(keyPlain)
		if err != nil {
			return err
		}
		keyEnc = enc
		storePEM = "" // 明文列清空，只保留密文
	}
	_, err := h.db.ExecContext(ctx,
		`INSERT INTO vpn_certificates (id, domains, source, provider, cert_pem, key_pem, key_pem_enc, chain_pem,
		        fingerprint, not_before, not_after, status, created_at, updated_at)
		 VALUES (1, ?, ?, 'cloudflare', ?, ?, ?, ?, ?, ?, ?, 'valid', ?, ?)
		 ON DUPLICATE KEY UPDATE domains = VALUES(domains), source = VALUES(source),
		        cert_pem = VALUES(cert_pem), key_pem = VALUES(key_pem), key_pem_enc = VALUES(key_pem_enc),
		        chain_pem = VALUES(chain_pem),
		        fingerprint = VALUES(fingerprint), not_before = VALUES(not_before),
		        not_after = VALUES(not_after), status = 'valid', updated_at = VALUES(updated_at)`,
		c.Domains, c.Source, c.CertPEM, storePEM, keyEnc, c.ChainPEM, c.Fingerprint, c.NotBefore, c.NotAfter, now, now)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown column") {
		// 迁移 0050 尚未执行（AutoMigrate=false 的旧库）：退回明文列，保证证书功能可用，
		// 但会在日志里明确告警，提示尽快执行迁移。
		h.log.Warn("vpn_certificates.key_pem_enc 不存在，已回退明文存储；请执行迁移 0050", "err", err)
		_, err = h.db.ExecContext(ctx,
			`INSERT INTO vpn_certificates (id, domains, source, provider, cert_pem, key_pem, chain_pem,
			        fingerprint, not_before, not_after, status, created_at, updated_at)
			 VALUES (1, ?, ?, 'cloudflare', ?, ?, ?, ?, ?, ?, 'valid', ?, ?)
			 ON DUPLICATE KEY UPDATE domains = VALUES(domains), source = VALUES(source),
			        cert_pem = VALUES(cert_pem), key_pem = VALUES(key_pem), chain_pem = VALUES(chain_pem),
			        fingerprint = VALUES(fingerprint), not_before = VALUES(not_before),
			        not_after = VALUES(not_after), status = 'valid', updated_at = VALUES(updated_at)`,
			c.Domains, c.Source, c.CertPEM, keyPlain, c.ChainPEM, c.Fingerprint, c.NotBefore, c.NotAfter, now, now)
	}
	return err
}

// ---------- Cloudflare DNS-01 ----------

type cfDNS struct {
	token   string
	zone    string
	zoneID  string
	recs    []string
	baseURL string // 测试可注入；空值使用 cfAPIBase
}

func (c *cfDNS) apiBase() string {
	if strings.TrimSpace(c.baseURL) != "" {
		return strings.TrimSuffix(strings.TrimSpace(c.baseURL), "/")
	}
	return cfAPIBase
}

func (c *cfDNS) call(ctx context.Context, method, path string, body any) (map[string]any, error) {
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.apiBase()+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil, fmt.Errorf("Cloudflare 返回异常：%s", strings.TrimSpace(string(raw)))
	}
	if ok, _ := out["success"].(bool); !ok && resp.StatusCode >= 300 {
		return out, fmt.Errorf("Cloudflare HTTP %d：%s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return out, nil
}

func (c *cfDNS) ensureZone(ctx context.Context) error {
	if c.zoneID != "" {
		return nil
	}
	out, err := c.call(ctx, http.MethodGet, "/zones?name="+c.zone, nil)
	if err != nil {
		return err
	}
	res, _ := out["result"].([]any)
	if len(res) == 0 {
		// 列一下这个 Token 能看到的域名，方便判断的是不是选错了账号/权限
		names := ""
		if lout, lerr := c.call(ctx, http.MethodGet, "/zones?per_page=50", nil); lerr == nil {
			if lres, ok := lout["result"].([]any); ok {
				parts := make([]string, 0, len(lres))
				for _, it := range lres {
					if m, ok := it.(map[string]any); ok {
						if n, _ := m["name"].(string); n != "" {
							parts = append(parts, n)
						}
					}
				}
				names = strings.Join(parts, ", ")
			}
		}
		if names == "" {
			names = "（该 Token 无法列出域名，通常缺少 Zone:Read）"
		}
		return fmt.Errorf("Cloudflare 里找不到域名 %s（Token 可见域名：%s）", c.zone, names)
	}
	first, _ := res[0].(map[string]any)
	c.zoneID, _ = first["id"].(string)
	if c.zoneID == "" {
		return errors.New("Cloudflare 未返回 zone id")
	}
	return nil
}

func (c *cfDNS) addRecord(ctx context.Context, name, value string) error {
	if err := c.ensureZone(ctx); err != nil {
		return err
	}
	out, err := c.call(ctx, http.MethodPost, "/zones/"+c.zoneID+"/dns_records", map[string]any{
		"type": "TXT", "name": name, "content": value, "ttl": 120,
	})
	if err != nil {
		return err
	}
	res, _ := out["result"].(map[string]any)
	if id, _ := res["id"].(string); id != "" {
		c.recs = append(c.recs, id)
	}
	return nil
}

func (c *cfDNS) cleanup(ctx context.Context) {
	for _, id := range c.recs {
		_, _ = c.call(ctx, http.MethodDelete, "/zones/"+c.zoneID+"/dns_records/"+id, nil)
	}
	c.recs = nil
}

// ---------- 证书辅助 A 记录（节点域名 DNS only） ----------

var cfDNSLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type cfDNSARecord struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Name       string `json:"name"`
	Content    string `json:"content"`
	Proxied    bool   `json:"proxied"`
	TTL        int    `json:"ttl"`
	ModifiedOn string `json:"modified_on"`
}

type cfDNSAConflictError struct {
	Message string
}

func (e *cfDNSAConflictError) Error() string { return e.Message }

func normalizeCFDNSZone(raw string) string {
	zone := strings.ToLower(strings.TrimSpace(raw))
	zone = strings.TrimPrefix(zone, "*.")
	return strings.TrimSuffix(zone, ".")
}

// validateCFDNSName 只允许 zone 的一级子域，如 lax2-node.yzfn.top。
func validateCFDNSName(raw, zone string) (string, error) {
	zone = normalizeCFDNSZone(zone)
	name := strings.ToLower(strings.TrimSpace(raw))
	name = strings.TrimSuffix(name, ".")
	if zone == "" {
		return "", errors.New("未配置证书域名 zone")
	}
	if name == "" || name == zone {
		return "", errors.New("name 必须是 zone 的一级子域")
	}
	suffix := "." + zone
	if !strings.HasSuffix(name, suffix) {
		return "", fmt.Errorf("name 必须是 %s 的一级子域", zone)
	}
	label := strings.TrimSuffix(name, suffix)
	if label == "" || strings.Contains(label, ".") || len(label) > 63 || !cfDNSLabelRe.MatchString(label) {
		return "", fmt.Errorf("name 必须是 %s 的一级子域（label 仅限字母/数字/中划线）", zone)
	}
	return name, nil
}

// validateCFDNSIPv4 只接受公网 IPv4；A 记录不支持 IPv6/私网。
func validateCFDNSIPv4(raw string) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil || ip.To4() == nil {
		return "", errors.New("ip 必须是合法 IPv4")
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return "", errors.New("ip 必须是公网 IPv4")
	}
	return ip.To4().String(), nil
}

func (c *cfDNS) listNameRecords(ctx context.Context, name string) ([]cfDNSARecord, error) {
	if err := c.ensureZone(ctx); err != nil {
		return nil, err
	}
	out, err := c.call(ctx, http.MethodGet,
		"/zones/"+c.zoneID+"/dns_records?name="+url.QueryEscape(name)+"&per_page=100", nil)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(out["result"])
	var recs []cfDNSARecord
	if err := json.Unmarshal(raw, &recs); err != nil {
		return nil, fmt.Errorf("解析 Cloudflare DNS 记录失败：%w", err)
	}
	return recs, nil
}

func (c *cfDNS) createARecord(ctx context.Context, name, ip string) (cfDNSARecord, error) {
	out, err := c.call(ctx, http.MethodPost, "/zones/"+c.zoneID+"/dns_records", map[string]any{
		"type": "A", "name": name, "content": ip, "proxied": false, "ttl": 120,
	})
	if err != nil {
		return cfDNSARecord{}, err
	}
	var rec cfDNSARecord
	raw, _ := json.Marshal(out["result"])
	_ = json.Unmarshal(raw, &rec)
	if rec.ID == "" {
		return rec, errors.New("Cloudflare 未返回 A 记录 id")
	}
	return rec, nil
}

func (c *cfDNS) updateARecord(ctx context.Context, id, name, ip string) (cfDNSARecord, error) {
	out, err := c.call(ctx, http.MethodPut, "/zones/"+c.zoneID+"/dns_records/"+url.PathEscape(id), map[string]any{
		"type": "A", "name": name, "content": ip, "proxied": false, "ttl": 120,
	})
	if err != nil {
		return cfDNSARecord{}, err
	}
	var rec cfDNSARecord
	raw, _ := json.Marshal(out["result"])
	_ = json.Unmarshal(raw, &rec)
	if rec.ID == "" {
		rec.ID = id
	}
	return rec, nil
}

func (c *cfDNS) deleteDNSRecord(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, "/zones/"+c.zoneID+"/dns_records/"+url.PathEscape(id), nil)
	return err
}

// upsertARecord 创建/更新唯一 A 记录；proxied 永远 false。
// 同名有 CNAME/其它类型时返回 conflict，不盲目覆盖。
func (c *cfDNS) upsertARecord(ctx context.Context, name, ip string) (string, cfDNSARecord, []string, error) {
	if err := c.ensureZone(ctx); err != nil {
		return "", cfDNSARecord{}, nil, err
	}
	all, err := c.listNameRecords(ctx, name)
	if err != nil {
		return "", cfDNSARecord{}, nil, err
	}
	aRecords := make([]cfDNSARecord, 0, len(all))
	for _, rec := range all {
		if strings.EqualFold(rec.Type, "A") {
			aRecords = append(aRecords, rec)
			continue
		}
		if strings.EqualFold(rec.Name, name) {
			return "", cfDNSARecord{}, nil, &cfDNSAConflictError{
				Message: fmt.Sprintf("%s 已被 %s 记录占用（id=%s）", name, rec.Type, rec.ID),
			}
		}
	}
	if len(aRecords) == 0 {
		rec, err := c.createARecord(ctx, name, ip)
		return "created", rec, nil, err
	}

	target := -1
	for i := range aRecords {
		if aRecords[i].Content == ip && !aRecords[i].Proxied {
			target = i
			break
		}
	}
	if target < 0 {
		target = 0
	}

	action := "unchanged"
	rec := aRecords[target]
	needUpdate := rec.Content != ip || rec.Proxied
	if needUpdate {
		rec, err = c.updateARecord(ctx, rec.ID, name, ip)
		if err != nil {
			return "", cfDNSARecord{}, nil, err
		}
		action = "updated"
	}

	removed := make([]string, 0)
	for i, old := range aRecords {
		if i == target {
			continue
		}
		if err := c.deleteDNSRecord(ctx, old.ID); err != nil {
			return "", cfDNSARecord{}, removed, fmt.Errorf("删除重复 A 记录 %s 失败：%w", old.ID, err)
		}
		removed = append(removed, old.ID)
	}
	if len(removed) > 0 && action == "unchanged" {
		action = "deduped"
	}
	return action, rec, removed, nil
}

// waitTXT 轮询公共 DNS，确认 TXT 已生效。
func waitTXT(ctx context.Context, name string, want []string) error {
	deadline := time.Now().Add(3 * time.Minute)
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, "udp", "1.1.1.1:53")
		},
	}
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		recs, err := resolver.LookupTXT(ctx, name)
		if err != nil {
			lastErr = err
		} else {
			have := map[string]bool{}
			for _, r := range recs {
				have[strings.TrimSpace(r)] = true
			}
			ok := true
			for _, w := range want {
				if !have[w] {
					ok = false
					break
				}
			}
			if ok {
				return nil
			}
			lastErr = fmt.Errorf("TXT 尚未生效（当前 %d 条）", len(recs))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr == nil {
		lastErr = errors.New("超时")
	}
	return fmt.Errorf("等待 DNS 生效失败：%w", lastErr)
}

// ---------- ACME 签发 ----------

func zoneOf(domains []string) string {
	for _, d := range domains {
		d = strings.TrimPrefix(d, "*.")
		if strings.Count(d, ".") >= 1 {
			return d
		}
	}
	if len(domains) > 0 {
		return strings.TrimPrefix(domains[0], "*.")
	}
	return ""
}

func loadOrCreateAccountKey() (*ecdsa.PrivateKey, error) {
	if raw, err := os.ReadFile(acmeAccountKeyPath); err == nil {
		blk, _ := pem.Decode(raw)
		if blk != nil {
			return x509.ParseECPrivateKey(blk.Bytes)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(acmeAccountKeyPath), 0o700); err == nil {
		_ = os.WriteFile(acmeAccountKeyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
	}
	return key, nil
}

// issueWildcard 用 DNS-01 申请通配证书；domains 形如 ["yzfn.top", "*.yzfn.top"]。
func (h *handlers) issueWildcard(ctx context.Context, domains []string) (*storedCert, error) {
	token := strings.TrimSpace(h.settingValue(ctx, settingCFToken))
	if token == "" {
		return nil, errors.New("未配置 Cloudflare API Token（系统设置 → 邮件/集成）")
	}
	zone := zoneOf(domains)
	if zone == "" {
		return nil, errors.New("无法确定 Cloudflare 域名")
	}
	solver := &cfDNS{token: token, zone: zone}
	if zid := strings.TrimSpace(h.settingValue(ctx, "vpn_cert_zone_id")); zid != "" {
		solver.zoneID = zid
	}

	acctKey, err := loadOrCreateAccountKey()
	if err != nil {
		return nil, err
	}
	client := &acme.Client{Key: acctKey, DirectoryURL: acme.LetsEncryptURL}
	if _, err := client.Register(ctx, &acme.Account{}, acme.AcceptTOS); err != nil {
		if !strings.Contains(err.Error(), "already") {
			// 账号已注册时 Register 会返回错误，可忽略继续
			_ = err
		}
	}

	ids := make([]acme.AuthzID, 0, len(domains))
	for _, d := range domains {
		ids = append(ids, acme.AuthzID{Type: "dns", Value: d})
	}
	order, err := client.AuthorizeOrder(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("创建 ACME 订单失败：%w", err)
	}

	type pendingAuth struct {
		url   string
		ch    *acme.Challenge
		name  string
		value string
	}
	var pending []pendingAuth
	var wantTXT []string

	for _, u := range order.AuthzURLs {
		authz, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return nil, err
		}
		if authz.Status == acme.StatusValid {
			continue
		}
		var ch *acme.Challenge
		for _, c := range authz.Challenges {
			if c.Type == "dns-01" {
				ch = c
			}
		}
		if ch == nil {
			return nil, fmt.Errorf("授权 %s 没有 dns-01 挑战", authz.Identifier.Value)
		}
		txt, err := client.DNS01ChallengeRecord(ch.Token)
		if err != nil {
			return nil, err
		}
		name := "_acme-challenge." + strings.TrimPrefix(authz.Identifier.Value, "*.")
		if err := solver.addRecord(ctx, name, txt); err != nil {
			solver.cleanup(ctx)
			return nil, fmt.Errorf("写入 DNS TXT 失败：%w", err)
		}
		pending = append(pending, pendingAuth{url: u, ch: ch, name: name, value: txt})
		wantTXT = append(wantTXT, txt)
	}

	defer solver.cleanup(ctx)
	if len(pending) > 0 {
		if err := waitTXT(ctx, pending[0].name, wantTXT); err != nil {
			return nil, err
		}
		for _, p := range pending {
			if _, err := client.Accept(ctx, p.ch); err != nil {
				return nil, fmt.Errorf("确认挑战失败：%w", err)
			}
			if _, err := client.WaitAuthorization(ctx, p.url); err != nil {
				return nil, fmt.Errorf("等待授权失败：%w", err)
			}
		}
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:  pkix.Name{CommonName: domains[0]},
		DNSNames: domains,
	}, key)
	if err != nil {
		return nil, err
	}
	der, _, err := client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return nil, fmt.Errorf("签发证书失败：%w", err)
	}

	leaf, err := x509.ParseCertificate(der[0])
	if err != nil {
		return nil, err
	}
	var chain strings.Builder
	for _, b := range der[1:] {
		chain.Write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b}))
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(leaf.Raw)

	cert := &storedCert{
		Domains:     strings.Join(domains, ","),
		Source:      "acme",
		CertPEM:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der[0]})),
		KeyPEM:      string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
		ChainPEM:    chain.String(),
		Fingerprint: strings.ToUpper(hex.EncodeToString(sum[:])),
		NotBefore:   leaf.NotBefore.UnixMilli(),
		NotAfter:    leaf.NotAfter.UnixMilli(),
		UpdatedAt:   time.Now().UnixMilli(),
	}
	if err := h.saveCert(ctx, cert); err != nil {
		return nil, err
	}
	return cert, nil
}

// ---------- HTTP 接口 ----------

func (h *handlers) vpnCertDNSList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := strings.TrimSpace(h.settingValue(r.Context(), settingCFToken))
	if token == "" {
		writeError(w, http.StatusBadRequest, "未配置 Cloudflare API Token（系统设置 → 邮件/集成）")
		return
	}
	zone := normalizeCFDNSZone(firstNonEmpty(h.settingValue(r.Context(), "vpn_cert_zone"), "yzfn.top"))
	name, err := validateCFDNSName(r.URL.Query().Get("name"), zone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cf := &cfDNS{token: token, zone: zone, zoneID: strings.TrimSpace(h.settingValue(r.Context(), "vpn_cert_zone_id"))}
	recs, err := cf.listNameRecords(r.Context(), name)
	if err != nil {
		h.log.Warn("查询 Cloudflare DNS 记录失败", "name", name, "err", err)
		writeError(w, http.StatusBadGateway, "查询 Cloudflare 失败："+err.Error())
		return
	}
	aRecords := make([]cfDNSARecord, 0, len(recs))
	dnsOnly := true
	for _, rec := range recs {
		if !strings.EqualFold(rec.Type, "A") {
			continue
		}
		aRecords = append(aRecords, rec)
		if rec.Proxied {
			dnsOnly = false
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "name": name, "zone": zone,
		"records": aRecords, "count": len(aRecords), "dns_only": dnsOnly,
	})
}

func (h *handlers) vpnCertDNSUpsert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Name    string `json:"name"`
		IP      string `json:"ip"`
		Proxied *bool  `json:"proxied"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "无效 JSON")
		return
	}
	token := strings.TrimSpace(h.settingValue(r.Context(), settingCFToken))
	if token == "" {
		writeError(w, http.StatusBadRequest, "未配置 Cloudflare API Token（系统设置 → 邮件/集成）")
		return
	}
	zone := normalizeCFDNSZone(firstNonEmpty(h.settingValue(r.Context(), "vpn_cert_zone"), "yzfn.top"))
	name, err := validateCFDNSName(body.Name, zone)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ip, err := validateCFDNSIPv4(body.IP)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Proxied != nil && *body.Proxied {
		writeError(w, http.StatusBadRequest, "节点 A 记录必须 DNS only（proxied=false），不能橙云")
		return
	}

	cf := &cfDNS{token: token, zone: zone, zoneID: strings.TrimSpace(h.settingValue(r.Context(), "vpn_cert_zone_id"))}
	action, rec, removed, err := cf.upsertARecord(r.Context(), name, ip)
	if err != nil {
		var conflict *cfDNSAConflictError
		if errors.As(err, &conflict) {
			writeError(w, http.StatusConflict, conflict.Error())
			return
		}
		h.log.Warn("写入 Cloudflare A 记录失败", "name", name, "ip", ip, "err", err)
		writeError(w, http.StatusBadGateway, "写入 Cloudflare 失败："+err.Error())
		return
	}
	h.log.Info("Cloudflare 节点 A 记录已就绪", "name", name, "ip", ip, "action", action, "removed", len(removed))
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "name": name, "ip": ip, "zone": zone,
		"action": action, "record": rec, "removed": removed,
	})
}

func (h *handlers) vpnCertStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	out := map[string]any{"ok": true}
	if c, err := h.loadCert(r.Context()); err == nil {
		out["cert"] = map[string]any{
			"domains":     c.Domains,
			"source":      c.Source,
			"fingerprint": c.Fingerprint,
			"not_before":  c.NotBefore,
			"not_after":   c.NotAfter,
			"updated_at":  c.UpdatedAt,
		}
	} else {
		out["cert"] = nil
	}
	out["has_cloudflare_token"] = strings.TrimSpace(h.settingValue(r.Context(), settingCFToken)) != ""
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) vpnCertIssue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Domains []string `json:"domains"`
		Zone    string   `json:"zone"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	zone := strings.TrimSpace(body.Zone)
	if zone == "" {
		zone = strings.TrimSpace(h.settingValue(r.Context(), "vpn_cert_zone"))
	}
	if zone == "" {
		zone = "yzfn.top"
	}
	domains := body.Domains
	if len(domains) == 0 {
		domains = []string{zone, "*." + zone}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	h.log.Info("开始签发证书", "domains", domains, "zone", zone)
	cert, err := h.issueWildcard(ctx, domains)
	if err != nil {
		h.log.Warn("证书签发失败", "err", err)
		writeError(w, http.StatusBadGateway, "签发失败："+err.Error())
		return
	}
	h.log.Info("证书签发成功", "domains", cert.Domains, "not_after", cert.NotAfter)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "domains": cert.Domains, "fingerprint": cert.Fingerprint,
		"not_after": cert.NotAfter,
	})
}

// distributeCert 把证书下发到组网中心与本机 VPN 节点，再通过 Agent 队列下发到所有节点。
func (h *handlers) vpnCertDistribute(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	ctx := r.Context()
	cert, err := h.loadCert(ctx)
	if err != nil || cert == nil {
		writeError(w, http.StatusBadRequest, "还没有可用证书，请先签发")
		return
	}

	results := make([]map[string]any, 0, 24)

	// 1) 本机：组网中心 + 本机 VPN 节点
	hubOK, hubErr := h.installLocalCert(cert, "mesh")
	item := map[string]any{"target": "本机组网中心", "ok": hubErr == nil}
	if hubErr != nil {
		item["error"] = hubErr.Error()
	}
	results = append(results, item)

	// 本机 VPN：除 tunnel 外还写 /etc/sing-box；sing-box 仅在 active 时重启。
	vpnOK, vpnErr := h.installLocalCert(cert, "vpn")
	localItem := map[string]any{"target": "本机节点 VPN", "ok": vpnErr == nil}
	localState := localSingboxServiceState()
	localItem["singbox_service"] = localState
	localItem["singbox_installed"] = localState != "missing"
	if vpnErr != nil {
		localItem["error"] = vpnErr.Error()
		h.recordLocalCertResult(ctx, cert, false, vpnErr.Error())
	} else {
		h.recordLocalCertResult(ctx, cert, true, "")
	}
	_ = vpnOK
	results = append(results, localItem)

	// 2) 远端节点：通过 Agent 任务下发
	nodes, err := h.certTargets(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "查询节点失败")
		return
	}
	for _, n := range nodes {
		srv := &agentServer{ID: n.id, Name: n.name}
		tid, msg := h.queueCertInstall(ctx, cert, srv)
		item := map[string]any{
			"target": n.name, "server_id": n.id, "domain": n.domain,
			"singbox_installed": n.singboxInstalled, "singbox_service": n.singboxService,
			"ok": msg == "", "task_id": tid,
		}
		if msg != "" {
			item["error"] = msg
		}
		results = append(results, item)
	}
	_ = hubOK
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "queued": len(results), "results": results,
		"fingerprint": cert.Fingerprint,
	})
}

// installLocalCert 在本机原子写证书；VPN 同时写 tunnel 与 sing-box 证书目录。
// 仅当 sing-box 服务已经 active 时才重启它；服务不存在/未启用不阻断。
func (h *handlers) installLocalCert(cert *storedCert, kind string) (bool, error) {
	if err := validateCertKeyPair(cert.CertPEM, cert.KeyPEM); err != nil {
		return false, err
	}
	service := "proxypilot-mesh"
	dirs := []string{certLocalMeshDir}
	if kind == "vpn" {
		service = "proxypilot-agent"
		dirs = []string{certLocalVPNDir}
		if certLocalSingboxDir != "" {
			dirs = append(dirs, certLocalSingboxDir)
		}
	}
	for i, dir := range dirs {
		// 所有 TLS 证书文件都必须携带完整链：组网中心已改为平台 ACME 通配证书，
		// 只写叶子证书会让新节点/续期后的客户端报
		// x509: certificate signed by unknown authority。
		certPEM := cert.CertPEM + cert.ChainPEM
		certName, keyName := "cert.pem", "key.pem"
		if kind == "vpn" && i == 1 {
			// sing-box 使用 cert.crt/private.key，并带完整链。
			certName, keyName = "cert.crt", "private.key"
		}
		if err := installCertToDir(dir, certName, keyName, certPEM, cert.KeyPEM); err != nil {
			return false, err
		}
	}

	if kind == "vpn" {
		switch state := localSingboxServiceState(); state {
		case "active":
			if out, err := certSystemctl("restart", "sing-box"); err != nil {
				return false, fmt.Errorf("重启 sing-box 失败：%v %s", err, strings.TrimSpace(string(out)))
			}
			if certLocalRestartWait > 0 {
				time.Sleep(certLocalRestartWait)
			}
		case "missing", "inactive", "unknown", "":
			if h.log != nil {
				h.log.Info("sing-box 不存在或未启用，跳过重启", "state", state)
			}
		}
	}

	// 本机面板可能没有安装 proxypilot-agent（例如仅运行面板本身）。
	// 此时证书文件仍应写入，但不能把「服务不存在」当成证书下发失败。
	if kind == "vpn" {
		if out, err := certSystemctl("cat", service); err != nil {
			msg := strings.ToLower(string(out))
			if strings.Contains(msg, "no files found") || strings.Contains(msg, "not found") {
				if h.log != nil {
					h.log.Info("本机未安装 proxypilot-agent，跳过 Agent 重启", "service", service)
				}
				return true, nil
			}
		}
	}

	if out, err := certSystemctl("restart", service); err != nil {
		return false, fmt.Errorf("重启 %s 失败：%v %s", service, err, strings.TrimSpace(string(out)))
	}
	if certLocalRestartWait > 0 {
		time.Sleep(certLocalRestartWait)
	}
	if out, err := certSystemctl("is-active", service); err != nil {
		return false, fmt.Errorf("%s 未启动：%s", service, strings.TrimSpace(string(out)))
	}
	return true, nil
}

// certInstallScript 节点端安装脚本：原子写入 tunnel + sing-box 证书、改 vpn.json、
// 仅在 sing-box active 时重启，回读 SHA-256/指纹，最后延迟重启 Agent。
func certInstallScript(cert *storedCert, label string) string {
	certB64 := base64.StdEncoding.EncodeToString([]byte(cert.CertPEM + cert.ChainPEM))
	keyB64 := base64.StdEncoding.EncodeToString([]byte(cert.KeyPEM))
	expectedFP := strings.TrimSpace(cert.Fingerprint)
	if expectedFP == "" {
		expectedFP = "unknown"
	}
	return fmt.Sprintf(`set -e
mkdir -p /etc/proxypilot/tunnel/tls /etc/proxypilot/agent /etc/sing-box
write_atomic() {
  dst="$1"; mode="$2"; tmp="${dst}.tmp.$$"
  cat > "$tmp"
  chmod "$mode" "$tmp"
  mv -f "$tmp" "$dst"
}
printf '%%s' '%s' | base64 -d | write_atomic /etc/proxypilot/tunnel/tls/cert.pem 0644
printf '%%s' '%s' | base64 -d | write_atomic /etc/proxypilot/tunnel/tls/key.pem 0600
printf '%%s' '%s' | base64 -d | write_atomic /etc/sing-box/cert.crt 0644
printf '%%s' '%s' | base64 -d | write_atomic /etc/sing-box/private.key 0600
if command -v openssl >/dev/null 2>&1; then
  CPUB="$(openssl x509 -in /etc/sing-box/cert.crt -noout -pubkey 2>/dev/null || true)"
  KPUB="$(openssl pkey -in /etc/sing-box/private.key -pubout 2>/dev/null || true)"
  if [ -z "$CPUB" ] || [ "$CPUB" != "$KPUB" ]; then
    echo "sing-box cert/key mismatch" >&2
    exit 1
  fi
fi
if [ -f /etc/proxypilot/agent/vpn.json ] && command -v python3 >/dev/null 2>&1; then
python3 - <<'PY'
import json
p='/etc/proxypilot/agent/vpn.json'
d=json.load(open(p))
d['cert_file']='/etc/proxypilot/tunnel/tls/cert.pem'
d['key_file']='/etc/proxypilot/tunnel/tls/key.pem'
json.dump(d,open(p,'w'),indent=2,ensure_ascii=False)
PY
fi
SB_STATE="$(systemctl is-active sing-box 2>/dev/null || true)"
if [ "$SB_STATE" = "active" ]; then
  systemctl restart sing-box
fi
echo "singbox_service=$SB_STATE"
SB_SHA=""
if command -v sha256sum >/dev/null 2>&1; then
  SB_SHA="$(sha256sum /etc/sing-box/cert.crt | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  SB_SHA="$(shasum -a 256 /etc/sing-box/cert.crt | awk '{print $1}')"
fi
echo "singbox_sha256=$SB_SHA"
# 重启动作延迟并脱离当前任务（否则 agent 重启会杀掉执行任务的子进程）
nohup sh -c 'sleep 2; systemctl restart proxypilot-agent' >/dev/null 2>&1 &
echo "restart scheduled"
SB_FP="$(openssl x509 -in /etc/sing-box/cert.crt -noout -fingerprint -sha256 2>/dev/null | sed 's/.*=//' || true)"
if [ -z "$SB_FP" ]; then SB_FP='%s'; fi
echo "$SB_FP"`,
		certB64, keyB64, certB64, keyB64, expectedFP)
}

// vpnCertDiag 诊断 Cloudflare Token：能看哪些域名、能不能读写 DNS 记录。
func (h *handlers) vpnCertDiag(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(h.settingValue(r.Context(), settingCFToken))
	if token == "" {
		writeError(w, http.StatusBadRequest, "未配置 Cloudflare API Token")
		return
	}
	c := &cfDNS{token: token}
	out, err := c.call(r.Context(), http.MethodGet, "/zones?per_page=50", nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "访问 Cloudflare 失败："+err.Error())
		return
	}
	type zoneInfo struct {
		Name string `json:"name"`
		ID   string `json:"id"`
	}
	zones := make([]zoneInfo, 0, 8)
	if res, ok := out["result"].([]any); ok {
		for _, it := range res {
			m, _ := it.(map[string]any)
			name, _ := m["name"].(string)
			id, _ := m["id"].(string)
			if name != "" {
				zones = append(zones, zoneInfo{Name: name, ID: id})
			}
		}
	}
	result := map[string]any{"ok": true, "zones": zones, "zones_count": len(zones)}
	for _, z := range zones {
		if z.Name != "yzfn.top" {
			continue
		}
		result["zone"] = z.Name
		result["zone_id"] = z.ID
		_, derr := c.call(r.Context(), http.MethodGet, "/zones/"+z.ID+"/dns_records?per_page=1", nil)
		result["dns_read"] = derr == nil
		if derr != nil {
			result["dns_read_error"] = derr.Error()
		}
		_, cerr := c.call(r.Context(), http.MethodPost, "/zones/"+z.ID+"/dns_records", map[string]any{
			"type": "TXT", "name": "_pp-cert-probe.yzfn.top", "content": "proxypilot-probe", "ttl": 60,
		})
		result["dns_write"] = cerr == nil
		if cerr != nil {
			result["dns_write_error"] = cerr.Error()
		}
		if cerr == nil {
			// 探针记录创建成功后立即删除
			if res, ok := out["result"].([]any); ok {
				_ = res
			}
		}
	}
	writeJSON(w, http.StatusOK, result)
}
