package mailmcp

import (
	"context"
	"strings"

	pbmail "github.com/kspears/postbox/internal/mail"
)

type folderOut struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Unread uint32 `json:"unread"`
	Total  uint32 `json:"total"`
}

func (h *Handler) listFolders(ctx context.Context, s *session, _ noArgs) (any, error) {
	var folders []pbmail.Folder
	err := h.pool.Do(ctx, s.account(), func(c *pbmail.Conn) error {
		var err error
		folders, err = c.Folders()
		return err
	})
	if err != nil {
		return nil, err
	}
	out := []folderOut{}
	for _, f := range folders {
		if !f.Selectable || h.ownFolder(f.Name) {
			continue
		}
		role := string(f.Role)
		if role == "" {
			role = "none"
		}
		out = append(out, folderOut{Name: f.Name, Role: role, Unread: f.Unread, Total: f.Total})
	}
	return map[string]any{"folders": out}, nil
}

// ownFolder reports whether name is the server's folder or a folder inside it.
func (h *Handler) ownFolder(name string) bool {
	if name == h.cfg.Folder {
		return true
	}
	for _, sep := range []string{"/", "."} {
		if strings.HasPrefix(name, h.cfg.Folder+sep) {
			return true
		}
	}
	return false
}
