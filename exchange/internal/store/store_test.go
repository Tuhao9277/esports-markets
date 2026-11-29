package store

import (
	"os"
	"testing"
)

func TestSchemaMatchesContract(t *testing.T) {
	want, err := os.ReadFile("../../../contracts/db/schema.sql")
	if err != nil {
		t.Skipf("contracts not next to the module: %v", err)
	}
	if string(want) != Schema {
		t.Fatal("internal/store/schema.sql differs from contracts/db/schema.sql; copy the contract over it")
	}
}

func TestOpenMemoryAppliesSchema(t *testing.T) {
	db, err := OpenMemory()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('accounts','orders','trades','ledger_entries','klines')`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("tables = %d, err = %v", n, err)
	}
}
