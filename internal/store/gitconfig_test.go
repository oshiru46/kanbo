package store

import (
	"context"
	"errors"
	"testing"
)

func TestCleanGitConfig(t *testing.T) {
	good, err := CleanGitConfig([]GitSetting{{Key: " gpg.format ", Value: " ssh "}, {}, {Key: "gpg.ssh.program", Value: "C:/Program Files/kanbo/kanbo.exe"},
		{Key: "url.https://example.com/x y.insteadOf", Value: "x:"}, {Key: "commit.gpgsign", Value: ""}})
	if err != nil || len(good) != 4 || good[0] != (GitSetting{"gpg.format", "ssh"}) {
		t.Fatalf("good settings: %+v %v", good, err)
	}
	for name, bad := range map[string]GitSetting{
		"empty key":         {Key: "", Value: "x"},
		"no section":        {Key: "gpgformat", Value: "x"},
		"equals in key":     {Key: "gpg.format=ssh", Value: "x"},
		"empty name":        {Key: "gpg.", Value: "x"},
		"empty section":     {Key: ".format", Value: "x"},
		"bad section":       {Key: "gp g.format", Value: "x"},
		"name with a digit": {Key: "gpg.1format", Value: "x"},
		"name with _":       {Key: "gpg.for_mat", Value: "x"},
		"newline in value":  {Key: "gpg.format", Value: "a\nb"},
		"newline in key":    {Key: "gpg.for\nmat", Value: "x"},
	} {
		if _, err := CleanGitConfig([]GitSetting{bad}); !errors.Is(err, ErrBadInput) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := CleanGitConfig([]GitSetting{{Key: "gpg.format", Value: "ssh"}, {Key: "GPG.Format", Value: "openpgp"}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("the same key twice: %v", err)
	}
}

// The settings are kept with the repository, untouched by saving the rest of it, and found for the folders
// in it, in its environment.
func TestRepoGitConfig(t *testing.T) {
	st, _ := openTest(t)
	ctx := context.Background()
	env, err := st.SaveEnvironment(ctx, Environment{Name: "PC", Kind: EnvLocal, MaxParallel: 1, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := st.SaveEnvironment(ctx, Environment{Name: "WSL", Kind: EnvWSL, Target: "Ubuntu", MaxParallel: 1, Enabled: true})
	p, err := st.SaveProject(ctx, Project{Name: "Kanbo", Repo: `D:\workspace\kanbo`, EnvID: env.ID})
	if err != nil {
		t.Fatal(err)
	}
	r := p.Repos[0]
	if r.GitConfig == nil || len(r.GitConfig) != 0 {
		t.Fatalf("a new repository has settings: %+v", r.GitConfig)
	}
	if got, err := st.GitConfigFor(ctx, env.ID, `D:\workspace\kanbo`); err != nil || len(got) != 0 {
		t.Fatalf("none set: %+v %v", got, err)
	}
	if _, err := st.SetRepoGitConfig(ctx, r.ID, []GitSetting{{Key: "gpg.format=ssh"}}); !errors.Is(err, ErrBadInput) {
		t.Errorf("a bad key was saved: %v", err)
	}
	want := []GitSetting{{Key: "gpg.format", Value: "ssh"}, {Key: "commit.gpgsign", Value: "true"}}
	if r, err = st.SetRepoGitConfig(ctx, r.ID, want); err != nil || len(r.GitConfig) != 2 {
		t.Fatalf("saved: %+v %v", r, err)
	}
	r.Description = "changed"
	r.GitConfig = nil // a screen that does not know of them
	if r, err = st.SaveRepo(ctx, r); err != nil || len(r.GitConfig) != 2 || r.Description != "changed" {
		t.Fatalf("saving the repository lost its settings: %+v %v", r, err)
	}
	if p, err = st.SaveProject(ctx, Project{ID: p.ID, Name: "Kanbo", Repo: `D:\workspace\kanbo`, EnvID: env.ID}); err != nil || len(p.Repos[0].GitConfig) != 2 {
		t.Fatalf("saving the project lost them: %+v %v", p.Repos, err)
	}
	for _, c := range []struct {
		env   string
		paths []string
		n     int
	}{
		{env.ID, []string{`D:\workspace\kanbo`}, 2},
		{env.ID, []string{`d:/workspace/kanbo/internal`}, 2},
		{env.ID, []string{"", `D:\workspace\kanbo`}, 2},
		{env.ID, []string{`D:\workspace\other`}, 0},
		{other.ID, []string{`D:\workspace\kanbo`}, 0},
	} {
		got, err := st.GitConfigFor(ctx, c.env, c.paths...)
		if err != nil || len(got) != c.n {
			t.Errorf("%v in %s: %+v %v", c.paths, c.env, got, err)
		}
	}
	// Emptied: back to the repository's own settings.
	if r, err = st.SetRepoGitConfig(ctx, r.ID, []GitSetting{{Key: " ", Value: ""}}); err != nil || len(r.GitConfig) != 0 {
		t.Fatalf("emptied: %+v %v", r, err)
	}
	if got, _ := st.GitConfigFor(ctx, env.ID, `D:\workspace\kanbo`); len(got) != 0 {
		t.Errorf("after emptying: %+v", got)
	}
	if _, err := st.SetRepoGitConfig(ctx, "repo_nope", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown repository: %v", err)
	}
}
