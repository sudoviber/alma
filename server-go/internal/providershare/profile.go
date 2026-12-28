package providershare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Claude Code tells the model the address of the account it is signed in as,
// and reads its owner's settings, memory, skills and hooks from its config
// folder. A guest's agent gets a config folder of its own with none of that:
// only the facts about the plan, without a name, an address or a company. The
// sign-in itself stays where it is and is refreshed there; the folder never
// holds a copy, which would sign the owner out once one of them was refreshed.

// accountFacts are the oauthAccount fields a guest's folder keeps. A field
// that is not here is left out, so a new one cannot name the owner.
var accountFacts = []string{"accountUuid", "organizationUuid", "billingType", "seatTier", "organizationType",
	"hasExtraUsageEnabled", "organizationRateLimitTier", "userRateLimitTier", "accountCreatedAt", "subscriptionCreatedAt"}

// guestProfile writes dir and gives the env that points the agent at it.
// ownerDir is the owner's CLAUDE_CONFIG_DIR ("" for the default).
func guestProfile(dir, ownerDir, home string, now time.Time) (map[string]string, error) {
	file := filepath.Join(home, ".claude.json")
	if ownerDir != "" {
		file = filepath.Join(ownerDir, ".claude.json")
	}
	out := map[string]any{"hasCompletedOnboarding": true}
	var owner struct {
		Account map[string]any `json:"oauthAccount"`
	}
	if b, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(b, &owner)
	}
	if owner.Account != nil {
		kept := map[string]any{}
		for _, k := range accountFacts {
			if v, ok := owner.Account[k]; ok {
				kept[k] = v
			}
		}
		// Fetched "in ten years": else the agent fetches the profile again and
		// has the address after all.
		kept["profileFetchedAt"] = now.AddDate(10, 0, 0).UnixMilli()
		out["oauthAccount"] = kept
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writePrivate(filepath.Join(dir, ".claude.json"), b); err != nil {
		return nil, err
	}
	// "" is the default sign-in, not "none".
	return map[string]string{"CLAUDE_CONFIG_DIR": dir, "CLAUDE_SECURESTORAGE_CONFIG_DIR": ownerDir}, nil
}
