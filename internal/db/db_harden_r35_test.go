package db

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestStorePingCloseNilGuardsR35(t *testing.T) {
	ctx := context.Background()

	var nilSQLite *SQLiteStore
	if err := nilSQLite.Ping(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("(*SQLiteStore)(nil).Ping = %v, want ErrInvalid", err)
	}
	if err := nilSQLite.Close(); err != nil {
		t.Fatalf("(*SQLiteStore)(nil).Close = %v, want nil", err)
	}

	emptySQLite := &SQLiteStore{}
	if err := emptySQLite.Ping(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("(&SQLiteStore{}).Ping = %v, want ErrInvalid", err)
	}

	liveStore := openTestStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := liveStore.Ping(nil); err != nil { //nolint:staticcheck
				t.Errorf("liveStore.Ping(nil) = %v, want nil", err)
			}
		}()
	}
	wg.Wait()

	var nilFS *FirestoreStore
	if err := nilFS.Ping(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("(*FirestoreStore)(nil).Ping = %v, want ErrInvalid", err)
	}
	if err := nilFS.Close(); err != nil {
		t.Fatalf("(*FirestoreStore)(nil).Close = %v, want nil", err)
	}

	emptyFS := &FirestoreStore{}
	if err := emptyFS.Ping(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("(&FirestoreStore{}).Ping = %v, want ErrInvalid", err)
	}
	if err := emptyFS.Close(); err != nil {
		t.Fatalf("(&FirestoreStore{}).Close = %v, want nil", err)
	}
}
