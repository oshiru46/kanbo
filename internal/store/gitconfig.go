package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// Git settings of Kanbo's own for a repository of a project. The git Kanbo starts there (its commits, merges,
// worktrees) and the agent working on a step there (and whatever git it runs) see the repository's settings
// as they are (system, global, local), with these on top: only the keys listed here are changed. Nothing is
// written into the repository's or the user's configuration. None (the default) leaves everything as it is.
// What they are for first: having Kanbo's commits signed differently from the user's own (another key,
// another program), where the user's way needs the user (1Password asking, say).

// GitSetting is one git configuration key and the value Kanbo gives it.
type GitSetting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Bounds of a repository's git settings.
const (
	MaxGitSettings = 32
	maxGitKey      = 200
	maxGitValue    = 2000
)

func isAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// ValidGitKey says what is wrong with a git configuration key, or "" when git takes it: a section, an
// optional subsection, and a name, joined by dots ("gpg.format", "gpg.ssh.program", "url.<base>.insteadOf").
func ValidGitKey(key string) string {
	first, last := strings.IndexByte(key, '.'), strings.LastIndexByte(key, '.')
	switch {
	case key == "":
		return "キーが空です"
	case len(key) > maxGitKey:
		return fmt.Sprintf("キーが長すぎます（%d 文字まで）", maxGitKey)
	case strings.ContainsAny(key, "=\n\r\x00"):
		return "キーに = や改行は使えません"
	case first <= 0 || last == len(key)-1:
		return "キーは「セクション.名前」の形にします（例：gpg.format）"
	}
	for _, r := range key[:first] {
		if !isAlnum(r) && r != '-' {
			return "セクション（最初の . の前）に使えるのは英数字と - だけです"
		}
	}
	name := key[last+1:]
	if !(name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z') {
		return "名前（最後の . の後）は英字で始めます"
	}
	for _, r := range name {
		if !isAlnum(r) && r != '-' {
			return "名前（最後の . の後）に使えるのは英数字と - だけです"
		}
	}
	return ""
}

// CleanGitConfig checks a list of git settings as the human entered it: rows left empty are dropped, keys
// and values are trimmed, and a key that git would not take, or that is listed twice, is refused.
func CleanGitConfig(list []GitSetting) ([]GitSetting, error) {
	out := []GitSetting{}
	seen := map[string]bool{}
	for _, s := range list {
		s.Key, s.Value = strings.TrimSpace(s.Key), strings.TrimSpace(s.Value)
		if s.Key == "" && s.Value == "" {
			continue
		}
		if why := ValidGitKey(s.Key); why != "" {
			return nil, fmt.Errorf("%w: git の設定「%s」：%s", ErrBadInput, s.Key, why)
		}
		switch {
		case len(s.Value) > maxGitValue:
			return nil, fmt.Errorf("%w: git の設定「%s」の値が長すぎます（%d 文字まで）", ErrBadInput, s.Key, maxGitValue)
		case strings.ContainsAny(s.Value, "\n\r\x00"):
			return nil, fmt.Errorf("%w: git の設定「%s」の値に改行は使えません", ErrBadInput, s.Key)
		}
		// git does not tell case apart in the section and the name. Told apart here as a whole, the same key
		// written twice in different case is refused rather than one of them silently winning.
		low := strings.ToLower(s.Key)
		if seen[low] {
			return nil, fmt.Errorf("%w: git の設定「%s」が二度あります", ErrBadInput, s.Key)
		}
		seen[low] = true
		out = append(out, s)
	}
	if len(out) > MaxGitSettings {
		return nil, fmt.Errorf("%w: git の設定は %d 件までです", ErrBadInput, MaxGitSettings)
	}
	return out, nil
}

// GitValue is what git takes a key to be in a repository, once Kanbo's own settings are on top: the value
// and where it comes from, as git config --show-origin says it ("file:..."; "command line:" for one of
// Kanbo's). Set says the key has a value at all; Kanbo that the value is one of Kanbo's settings.
type GitValue struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Origin string `json:"origin"`
	Set    bool   `json:"set"`
	Kanbo  bool   `json:"kanbo"`
}

// GitConfigView is what the screen shows of a repository's git settings: Kanbo's own, and the values git
// works with. Available is false when git could not be asked (the environment out of reach, the folder
// gone): Note says why. Notes are other things worth knowing (an old git, Kanbo's own signing key).
type GitConfigView struct {
	RepoID      string       `json:"repo_id"`
	Environment string       `json:"environment"`
	Settings    []GitSetting `json:"settings"`
	Available   bool         `json:"available"`
	Note        string       `json:"note"`
	GitVersion  string       `json:"git_version"`
	Values      []GitValue   `json:"values"`
	Notes       []string     `json:"notes"`
}

func parseGitConfig(raw string) []GitSetting {
	out := []GitSetting{}
	if raw != "" {
		json.Unmarshal([]byte(raw), &out)
	}
	return out
}

// SetRepoGitConfig replaces the git settings of a repository of a project. An empty list goes back to the
// repository's own settings, unchanged.
func (s *Store) SetRepoGitConfig(ctx context.Context, repoID string, list []GitSetting) (Repo, error) {
	list, err := CleanGitConfig(list)
	if err != nil {
		return Repo{}, err
	}
	raw, _ := json.Marshal(list)
	var r Repo
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE project_repos SET git_config=? WHERE id=?`, string(raw), repoID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		r, err = getRepo(ctx, tx, repoID)
		return err
	})
	return r, err
}

// GitConfigFor returns the git settings of Kanbo's own for a repository in an environment: those of the
// project repository the given paths (the repository's folder, its top level) are in, run in that environment
// or left to the rules. Where several fit, the one nearest the paths wins. None: an empty list.
func (s *Store) GitConfigFor(ctx context.Context, envID string, paths ...string) ([]GitSetting, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+repoSelect+` FROM project_repos WHERE git_config NOT IN ('', '[]') ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	repos, err := scanRepos(rows)
	if err != nil {
		return nil, err
	}
	var best *Repo
	for i, r := range repos {
		if r.EnvID != "" && r.EnvID != envID {
			continue
		}
		for _, p := range paths {
			if p != "" && Under(p, r.Path) && (best == nil || len(normPath(r.Path)) > len(normPath(best.Path))) {
				best = &repos[i]
			}
		}
	}
	if best == nil {
		return []GitSetting{}, nil
	}
	return best.GitConfig, nil
}
