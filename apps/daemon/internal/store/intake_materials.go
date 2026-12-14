package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type MaterialRow struct {
	ID           string
	IntakeID     string
	ParentID     string
	Role         string
	Name         string
	ContentType  string
	Size         int64
	SHA256       string
	State        string
	Locator      string
	Owner        string
	Repo         string
	CreateKey    string
	Connector    string
	Conversation string
	Requester    string
	UploadKey    string
	Version      int
	Author       string
	Data         []byte
	CreatedAt    int64
}

const intakeMaterialFields = `id,intake_id,parent_id,role,name,content_type,size,sha256,state,locator,owner,repo,create_key,connector,conversation,requester,upload_key,version,author,created_at`

func scanMaterial(row interface{ Scan(...any) error }) (MaterialRow, error) {
	var r MaterialRow
	var intakeID, parentID sql.NullString
	if err := row.Scan(&r.ID, &intakeID, &parentID, &r.Role, &r.Name, &r.ContentType, &r.Size, &r.SHA256, &r.State, &r.Locator, &r.Owner, &r.Repo, &r.CreateKey, &r.Connector, &r.Conversation, &r.Requester, &r.UploadKey, &r.Version, &r.Author, &r.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MaterialRow{}, ErrNotFound
		}
		return MaterialRow{}, fmt.Errorf("scan intake material: %w", err)
	}
	r.IntakeID, r.ParentID = intakeID.String, parentID.String
	return r, nil
}

func scanMaterialData(row interface{ Scan(...any) error }) (MaterialRow, error) {
	var r MaterialRow
	var intakeID, parentID sql.NullString
	if err := row.Scan(&r.ID, &intakeID, &parentID, &r.Role, &r.Name, &r.ContentType, &r.Size, &r.SHA256, &r.State, &r.Locator, &r.Owner, &r.Repo, &r.CreateKey, &r.Connector, &r.Conversation, &r.Requester, &r.UploadKey, &r.Version, &r.Author, &r.CreatedAt, &r.Data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MaterialRow{}, ErrNotFound
		}
		return MaterialRow{}, fmt.Errorf("scan intake material: %w", err)
	}
	r.IntakeID, r.ParentID = intakeID.String, parentID.String
	return r, nil
}

func (tx *Tx) InsertMaterial(r MaterialRow) error {
	_, err := tx.Exec(`INSERT INTO intake_materials
		(id,intake_id,parent_id,role,name,content_type,size,sha256,state,locator,owner,repo,create_key,connector,conversation,requester,upload_key,version,author,data,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, nullIfEmpty(r.IntakeID), nullIfEmpty(r.ParentID), r.Role, r.Name, r.ContentType, r.Size, r.SHA256, r.State, r.Locator,
		r.Owner, r.Repo, r.CreateKey, r.Connector, r.Conversation, r.Requester, r.UploadKey, r.Version, r.Author, r.Data, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert intake material %s: %w", r.ID, err)
	}
	return nil
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (tx *Tx) Material(id string) (MaterialRow, error) {
	return scanMaterialData(tx.QueryRow("SELECT "+intakeMaterialFields+",data FROM intake_materials WHERE id=?", id))
}

func (tx *Tx) MaterialMeta(id string) (MaterialRow, error) {
	return scanMaterial(tx.QueryRow("SELECT "+intakeMaterialFields+" FROM intake_materials WHERE id=?", id))
}

func (tx *Tx) MaterialByIntakeOperation(intakeID, uploadKey string) (MaterialRow, error) {
	return scanMaterial(tx.QueryRow("SELECT "+intakeMaterialFields+" FROM intake_materials WHERE intake_id=? AND upload_key=?", intakeID, uploadKey))
}

func (tx *Tx) MaterialByWebOperation(owner, createKey, repo, uploadKey string) (MaterialRow, error) {
	return scanMaterial(tx.QueryRow("SELECT "+intakeMaterialFields+" FROM intake_materials WHERE owner=? AND create_key=? AND repo=? COLLATE NOCASE AND upload_key=?", owner, createKey, repo, uploadKey))
}

func (tx *Tx) MaterialByChannelOperation(connector, conversation, requester, repo, uploadKey string) (MaterialRow, error) {
	return scanMaterial(tx.QueryRow("SELECT "+intakeMaterialFields+" FROM intake_materials WHERE create_key='' AND connector=? AND conversation=? AND requester=? AND repo=? COLLATE NOCASE AND upload_key=?", connector, conversation, requester, repo, uploadKey))
}

func (tx *Tx) MaterialsByIntake(intakeID string) ([]MaterialRow, error) {
	rows, err := tx.Query("SELECT "+intakeMaterialFields+" FROM intake_materials WHERE intake_id=? ORDER BY created_at,id", intakeID)
	if err != nil {
		return nil, fmt.Errorf("list intake materials: %w", err)
	}
	defer rows.Close()
	var out []MaterialRow
	for rows.Next() {
		r, err := scanMaterial(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (tx *Tx) SaveMaterialState(id, state, locator string) error {
	res, err := tx.Exec("UPDATE intake_materials SET state=?,locator=? WHERE id=?", state, locator, id)
	if err != nil {
		return fmt.Errorf("save intake material state %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (tx *Tx) BindMaterialID(id, intakeID string) error {
	res, err := tx.Exec("UPDATE intake_materials SET intake_id=? WHERE id=? AND intake_id IS NULL", intakeID, id)
	if err != nil {
		return fmt.Errorf("bind intake material %s: %w", id, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

func (tx *Tx) DeleteUnboundMaterials(before int64) (int64, error) {
	res, err := tx.Exec(`WITH RECURSIVE keep(id) AS (
		SELECT parent_id FROM intake_materials WHERE parent_id IS NOT NULL AND (intake_id IS NOT NULL OR created_at>=?)
		UNION
		SELECT m.parent_id FROM intake_materials m JOIN keep ON m.id=keep.id WHERE m.parent_id IS NOT NULL
	)
	DELETE FROM intake_materials WHERE intake_id IS NULL AND created_at<? AND id NOT IN (SELECT id FROM keep)`, before, before)
	if err != nil {
		return 0, fmt.Errorf("delete unbound intake materials: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *Store) ReadSessionMaterial(ctx context.Context, intakeID, id string) (MaterialRow, error) {
	return scanMaterialData(s.db.QueryRowContext(ctx, "SELECT "+intakeMaterialFields+",data FROM intake_materials WHERE id=? AND intake_id=?", id, intakeID))
}

func (s *Store) ReadSessionMaterialMeta(ctx context.Context, intakeID, id string) (MaterialRow, error) {
	return scanMaterial(s.db.QueryRowContext(ctx, "SELECT "+intakeMaterialFields+" FROM intake_materials WHERE id=? AND intake_id=?", id, intakeID))
}
