package database_test

import (
	"testing"

	"daidai-panel/database"
	"daidai-panel/testutil"
)

// WAL 配 synchronous=NORMAL（1）；默认的 FULL 是 2。
func TestDatabaseUsesWALWithNormalSync(t *testing.T) {
	testutil.SetupTestEnv(t)
	var mode string
	var synchronous int
	database.DB.Raw("PRAGMA journal_mode").Scan(&mode)
	database.DB.Raw("PRAGMA synchronous").Scan(&synchronous)
	if mode != "wal" || synchronous != 1 {
		t.Fatalf("应为 wal + NORMAL(1)，实际 %s + %d", mode, synchronous)
	}
}
