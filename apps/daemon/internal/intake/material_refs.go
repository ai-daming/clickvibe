package intake

import (
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type MaterialScope struct {
	Owner  string
	Origin Origin
}

func (sc MaterialScope) valid() bool {
	if sc.Owner != "" {
		return sc.Origin == Origin{}
	}
	o := sc.Origin
	return o.Connector != "" && o.Conversation != "" && o.Requester != "" && !strings.EqualFold(o.Connector, "web")
}

func checkMaterialScope(row store.IntakeRow, scope MaterialScope) error {
	if scope.Owner != "" {
		if row.Owner == scope.Owner {
			return nil
		}
		return store.ErrNotFound
	}
	o := scope.Origin
	origin, err := unpack(row)
	if err != nil {
		return err
	}
	if origin.Origin != nil && row.Owner == "" &&
		origin.Origin.Connector == o.Connector && origin.Origin.Conversation == o.Conversation && origin.Origin.Requester == o.Requester {
		return nil
	}
	return store.ErrNotFound
}

func materialRowScope(m store.MaterialRow, scope MaterialScope) error {
	if m.IntakeID != "" {
		return store.ErrNotFound
	}
	if scope.Owner != "" {
		if m.Owner == scope.Owner {
			return nil
		}
		return store.ErrNotFound
	}
	o := scope.Origin
	if m.Connector == o.Connector && m.Conversation == o.Conversation && m.Requester == o.Requester {
		return nil
	}
	return store.ErrNotFound
}

func materialDomainOK(m store.MaterialRow, row store.IntakeRow, origin Origin) bool {
	if m.IntakeID != "" {
		return m.IntakeID == row.ID
	}
	if row.Owner != "" {
		key := strings.TrimPrefix(origin.Conversation, origin.Requester+"/")
		return m.Owner == row.Owner && m.CreateKey == key && strings.EqualFold(m.Repo, row.Repo)
	}
	return m.Connector == origin.Connector && m.Conversation == origin.Conversation &&
		m.Requester == origin.Requester && strings.EqualFold(m.Repo, row.Repo)
}

func bindMaterialRefs(tx *store.Tx, row store.IntakeRow, origin Origin, in *Input) error {
	refs := false
	for _, a := range in.Attachments {
		if a.ID != "" {
			refs = true
			break
		}
	}
	if !refs {
		return nil
	}
	if row.ID == "" || origin.Connector == "" || origin.Conversation == "" || origin.Requester == "" {
		return fmt.Errorf("%w: material binding scope", ErrInvalid)
	}
	if row.Owner == "" {
		if in.Actor != "" && in.Actor != origin.Requester {
			return store.ErrNotFound
		}
		if err := checkMaterialScope(row, MaterialScope{Origin: origin}); err != nil {
			return err
		}
	}
	for _, a := range in.Attachments {
		if a.ID == "" {
			continue
		}
		if a.DataBase64 != "" {
			return fmt.Errorf("%w: attachment %q combines id and data", ErrInvalid, a.Name)
		}
		for id := a.ID; ; {
			m, err := tx.MaterialMeta(id)
			if err != nil {
				return err
			}
			if !materialDomainOK(m, row, origin) {
				return store.ErrNotFound
			}
			if id == a.ID && ((a.Name != "" && a.Name != m.Name) || (a.ContentType != "" && a.ContentType != m.ContentType)) {
				return fmt.Errorf("%w: attachment %q does not match material metadata", ErrInvalid, a.Name)
			}
			if m.IntakeID == row.ID {
				break
			}
			if err := tx.BindMaterialID(id, row.ID); err != nil {
				return err
			}
			if m.ParentID == "" {
				break
			}
			id = m.ParentID
		}
	}
	return nil
}
