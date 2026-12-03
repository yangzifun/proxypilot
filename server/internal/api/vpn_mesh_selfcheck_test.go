package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testMeshCAAndLeaf(t *testing.T, domain string) (caPEM, leafPEM string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "ProxyPilot Mesh CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	leafPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}))
	return caPEM, leafPEM
}

func TestCheckMeshCertFile(t *testing.T) {
	caPEM, leafPEM := testMeshCAAndLeaf(t, "vpncenter.yzfn.top")
	dir := t.TempDir()
	path := filepath.Join(dir, "cert.pem")
	if err := os.WriteFile(path, []byte(leafPEM+caPEM), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	res := checkMeshCertFile(path, caPEM, "vpncenter.yzfn.top", now)
	if !res.OK || res.CertCount != 2 || res.Fingerprint == "" {
		t.Fatalf("合法证书链应通过：%+v", res)
	}
	if res := checkMeshCertFile(path, caPEM, "wrong.yzfn.top", now); res.OK {
		t.Fatalf("域名不一致应失败：%+v", res)
	}
	if res := checkMeshCertFile(filepath.Join(dir, "missing.pem"), caPEM, "vpncenter.yzfn.top", now); res.OK {
		t.Fatalf("缺失文件应失败：%+v", res)
	}

	// 仅叶子证书直接由 CA 签发：验证通过即可（兼容只有 leaf 的旧文件）。
	leafOnly := filepath.Join(dir, "leaf.pem")
	_ = os.WriteFile(leafOnly, []byte(leafPEM), 0o644)
	if res := checkMeshCertFile(leafOnly, caPEM, "vpncenter.yzfn.top", now); !res.OK || res.CertCount != 1 {
		t.Fatalf("单叶证书但可验证应通过：%+v", res)
	}
}

func TestMeshHeartbeatFieldNormalization(t *testing.T) {
	if got := normalizeMeshClientVersion("  v1.4.1  "); got != "v1.4.1" {
		t.Fatalf("version = %q", got)
	}
	if got := normalizeMeshClientVersion(strings.Repeat("v", 100)); len([]rune(got)) != 64 {
		t.Fatalf("version truncate=%d", len([]rune(got)))
	}
	if got := normalizeMeshClientError(strings.Repeat("e", 700)); len([]rune(got)) != 500 {
		t.Fatalf("error truncate=%d", len([]rune(got)))
	}
}
