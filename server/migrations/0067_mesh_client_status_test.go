package migrations_test

import (
	"strings"
	"testing"

	"github.com/yzfn/proxypilot/server/internal/db"
	"github.com/yzfn/proxypilot/server/migrations"
)

func TestMeshClientStatusMigration(t *testing.T) {
	body, err := migrations.FS.ReadFile("0067_vpn_mesh_client_status.sql")
	if err != nil {
		t.Fatalf("读取 0067 迁移失败：%v", err)
	}
	text := string(body)
	for _, want := range []string{
		"ALTER TABLE `vpn_mesh_nodes`",
		"`client_version` VARCHAR(64)",
		"`last_handshake_at` BIGINT",
		"`last_error` TEXT",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("0067 迁移缺少 %q", want)
		}
	}
	if len(db.SplitStatements(text)) != 1 {
		t.Fatal("0067 应为单条 ALTER 语句")
	}
}