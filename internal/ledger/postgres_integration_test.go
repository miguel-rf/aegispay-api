package ledger

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPostgresStoreContract(t *testing.T) {
	dbURL := os.Getenv("AEGISPAY_TEST_DATABASE_URL")
	if dbURL == "" {
		t.Skip("set AEGISPAY_TEST_DATABASE_URL to run PostgreSQL integration tests")
	}

	ctx := context.Background()
	store, err := NewPostgresStore(ctx, dbURL)
	if err != nil {
		t.Fatalf("failed to connect postgres: %v", err)
	}
	defer store.Close()

	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "migrations", "001_init.sql"))
	if err != nil {
		t.Fatalf("failed to read migration schema: %v", err)
	}
	if err := store.ApplySchema(ctx, string(schemaBytes)); err != nil {
		t.Fatalf("failed to apply schema: %v", err)
	}

	runLedgerContractSuite(t, store)
}
