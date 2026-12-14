package store

import (
	"errors"
	"fmt"
	"testing"
)

func TestIntakeMaterialsSchemaV37(t *testing.T) {
	path := t.TempDir() + "/daemon.sqlite"
	db := openStorePath(t, path)
	var version int
	if err := db.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("schema version %d error %v", version, err)
	}
	var table string
	if err := db.db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='intake_materials'").Scan(&table); err != nil || table != "intake_materials" {
		t.Fatalf("intake_materials table missing: %q %v", table, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openStorePath(t, path)
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIntakeMaterialsCascadeAndOperationKeys(t *testing.T) {
	db := openStorePath(t, t.TempDir()+"/daemon.sqlite")
	if err := db.Change(t.Context(), func(tx *Tx) error {
		if _, err := tx.Exec("INSERT INTO intake_sessions (id,owner,connector,conversation,repo,status,next_at,data) VALUES ('in_a','web:1','web','web:1/k','acme/app','processing',1,'{}')"); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "m1", IntakeID: "in_a", Name: "a.png", SHA256: "x", Size: 2, Data: []byte("aa"), UploadKey: "op1", CreatedAt: 1}); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "m2", Name: "b.png", SHA256: "y", Data: []byte("bb"), Owner: "web:1", Repo: "acme/app", CreateKey: "k", UploadKey: "op2", CreatedAt: 2}); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "m3", Name: "dup.png", SHA256: "z", Data: []byte("c"), Owner: "web:1", Repo: "acme/app", CreateKey: "k", UploadKey: "op2", CreatedAt: 3}); err == nil {
			t.Fatal("duplicate unbound operation key accepted")
		}
		row, err := tx.Material("m1")
		if err != nil || row.Size != 2 || string(row.Data) != "aa" {
			t.Fatalf("material m1 = %+v %v", row, err)
		}
		rows, err := tx.MaterialsByIntake("in_a")
		if err != nil || len(rows) != 1 || rows[0].ID != "m1" || rows[0].Data != nil {
			t.Fatalf("materials by intake = %+v %v", rows, err)
		}
		if _, err := tx.MaterialByIntakeOperation("in_a", "op1"); err != nil {
			t.Fatalf("intake operation lookup: %v", err)
		}
		if _, err := tx.MaterialByWebOperation("web:1", "k", "acme/app", "op2"); err != nil {
			t.Fatalf("web operation lookup: %v", err)
		}
		if _, err := tx.MaterialByWebOperation("web:1", "k", "acme/other", "op2"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("web operation lookup ignored repo: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(t.Context(), func(tx *Tx) error {
		if _, err := tx.Exec("DELETE FROM intake_sessions WHERE id='in_a'"); err != nil {
			return err
		}
		if _, err := tx.Material("m1"); err == nil {
			t.Fatal("bound material survived session delete")
		}
		if _, err := tx.Material("m2"); err != nil {
			t.Fatalf("unbound material was cascaded: %v", err)
		}
		n, err := tx.DeleteUnboundMaterials(3)
		if err != nil || n != 1 {
			t.Fatalf("cleanup removed %d %v", n, err)
		}
		if _, err := tx.Material("m2"); err == nil {
			t.Fatal("cleanup kept expired unbound material")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestIntakeMaterialsCleanupNotBlockedByChildFK(t *testing.T) {
	db := openStorePath(t, t.TempDir()+"/daemon.sqlite")
	if err := db.Change(t.Context(), func(tx *Tx) error {
		if _, err := tx.Exec("INSERT INTO intake_sessions (id,owner,connector,conversation,repo,status,next_at,data) VALUES ('in_keep','web:1','web','web:1/k','acme/app','processing',1,'{}')"); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "par", Name: "p.png", SHA256: "x", Data: []byte("p"), Owner: "web:1", Repo: "acme/app", CreateKey: "k", UploadKey: "op-p", CreatedAt: 1}); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "kid", ParentID: "par", Name: "c.png", SHA256: "y", Data: []byte("c"), Owner: "web:1", Repo: "acme/app", CreateKey: "k", UploadKey: "op-c", CreatedAt: 2}); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "old", Name: "o.png", SHA256: "o", Data: []byte("o"), Owner: "web:1", Repo: "acme/app", CreateKey: "k", UploadKey: "op-o", CreatedAt: 1}); err != nil {
			return err
		}
		if err := tx.InsertMaterial(MaterialRow{ID: "keepbound", IntakeID: "in_keep", ParentID: "old", Name: "kb.png", SHA256: "kb", Data: []byte("kb"), Owner: "web:1", UploadKey: "op-kb", CreatedAt: 2}); err != nil {
			return err
		}
		n, err := tx.DeleteUnboundMaterials(2)
		if err != nil || n != 0 {
			return fmt.Errorf("cutoff before child expiry removed %d: %w", n, err)
		}
		for _, id := range []string{"par", "kid", "old", "keepbound"} {
			if _, err := tx.Material(id); err != nil {
				return fmt.Errorf("material %s lost at cutoff 2: %w", id, err)
			}
		}
		n, err = tx.DeleteUnboundMaterials(3)
		if err != nil || n != 1 {
			return fmt.Errorf("cleanup at cutoff 3 removed %d: %w", n, err)
		}
		if _, err := tx.Material("kid"); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("expired child survived cleanup: %w", err)
		}
		if _, err := tx.Material("par"); !errors.Is(err, ErrNotFound) {
			return fmt.Errorf("expired parent survived cleanup: %w", err)
		}
		if _, err := tx.Material("old"); err != nil {
			return fmt.Errorf("parent of bound child lost: %w", err)
		}
		if _, err := tx.Material("keepbound"); err != nil {
			return fmt.Errorf("bound child lost: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
