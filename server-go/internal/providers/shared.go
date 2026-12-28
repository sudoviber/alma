package providers

import (
	"context"
	"time"

	"github.com/yetone/alma/server-go/internal/jsonx"
)

// CreateShared adds a provider for a Claude Code another computer shares
// (internal/providershare): an ACP one whose models are known already. Every
// window hears of it as of any new provider.
func (s *Service) CreateShared(ctx context.Context, name, command string, args, models []string, available any) (*jsonx.Object, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	id, now := generateID(), timestamp(time.Now())
	if _, err = tx.ExecContext(ctx, `insert into "providers" ("id", "name", "type", "models", "available_models", "api_key", "is_response_api", "use_max_completion_tokens", "image_generation_mode", "enabled", "acp_command", "acp_args", "created_at", "updated_at") values (?, ?, 'acp', ?, ?, 'acp-provider', 0, 0, 'sync', 1, ?, ?, ?, ?)`,
		id, name, jsonx.MarshalString(models), jsonx.MarshalString(available), command, jsonx.MarshalString(args), now, now); err != nil {
		return nil, err
	}
	row, err := providerByID(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.broadcast("provider_created", row)
	return row, nil
}
