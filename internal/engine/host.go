package engine

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"kanbo/internal/llm"
	"kanbo/internal/store"
)

// host is where a coding step's repository lives and where its git, its commands and its agent run: this
// machine, or a WSL distribution on it. In a distribution every path is a Linux path there, and nothing of
// the step touches the Windows side.
type host struct {
	distro string // empty: this machine
	// signer, when set, has the commits Kanbo makes here signed with a key of Kanbo's own (see gitSigned).
	signer CommitSigner
	// gitConfig is the repository's git settings of Kanbo's own (see store/gitconfig.go), as the environment
	// variables that give them to git, separated by NUL; empty: none. A string, so that hosts compare.
	gitConfig string
}

// withGitConfig is the host with git settings of Kanbo's own on top of the repository's: every program
// started there (git, the agent, the commands it asks for) gets them, as GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n>
// and GIT_CONFIG_VALUE_<n>, which git reads as if each were given with -c. Nothing is written into any
// configuration file. An empty list leaves git as it is: no variable is added.
func (h host) withGitConfig(list []store.GitSetting) host {
	h.gitConfig = strings.Join(gitConfigEnv(list), "\x00")
	return h
}

func gitConfigEnv(list []store.GitSetting) []string {
	if len(list) == 0 {
		return nil
	}
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(list))}
	for i, s := range list {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"="+s.Key, "GIT_CONFIG_VALUE_"+n+"="+s.Value)
	}
	return env
}

// gitEnv are the environment variables that carry the repository's git settings of Kanbo's own; nil: none.
func (h host) gitEnv() []string {
	if h.gitConfig == "" {
		return nil
	}
	return strings.Split(h.gitConfig, "\x00")
}

// forRepo is the host with the git settings of Kanbo's own for the repository at paths (its folder, its top
// level) in the environment.
func (e *Engine) forRepo(ctx context.Context, h host, envID string, paths ...string) host {
	list, err := e.Store.GitConfigFor(ctx, envID, paths...)
	if err != nil {
		slog.Warn("git settings of the repository", "repo", paths, "err", err)
	}
	return h.withGitConfig(list)
}

// CommitSigner has a git command sign the commit it creates with a key kept for Kanbo, instead of whatever
// the repository's settings say (the user's own key, as a rule, which may need the user: 1Password asking).
// GitSigning returns options to put before the git subcommand and environment variables for git, good for
// one commit; both nil when no key is chosen. ref says what the commit is for.
type CommitSigner interface {
	GitSigning(ctx context.Context, ref string) (opts, env []string)
}

// hostOf is the host of an environment, with this Kanbo's signer where it can sign.
func (e *Engine) hostOf(env store.Environment) host {
	h := hostOf(env)
	h.signer = e.Signer
	return h
}

func hostOf(env store.Environment) host {
	switch env.Kind {
	case store.EnvWSL:
		return host{distro: env.Target}
	case store.EnvRemote:
		return host{distro: llm.SSHTarget(env.Target)}
	}
	return host{}
}

func (h host) local() bool { return h.distro == "" }

// command prepares name to run in dir (empty: anywhere) with extra environment variables, as NAME=value.
func (h host) command(ctx context.Context, dir string, env []string, name string, args ...string) *exec.Cmd {
	if g := h.gitEnv(); g != nil {
		env = append(g, env...)
	}
	if h.local() {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		return cmd
	}
	if ssh, ok := llm.SSHHost(h.distro); ok {
		cmd := llm.SSHCommand(ctx, ssh, dir, env, name, args...)
		return cmd
	}
	// --exec starts the program directly, so the arguments arrive exactly as given, whatever they contain.
	wsl := []string{"-d", h.distro}
	if dir != "" {
		wsl = append(wsl, "--cd", dir)
	}
	cmd := exec.CommandContext(ctx, "wsl.exe", append(append(wsl, "--exec", name), args...)...)
	// WSLENV names the variables that are handed on into the distribution. WSL_UTF8 keeps wsl.exe's own
	// messages from coming out as UTF-16.
	names := []string{}
	if cur := os.Getenv("WSLENV"); cur != "" {
		names = append(names, cur)
	}
	for _, kv := range env {
		if i := strings.IndexByte(kv, '='); i > 0 {
			names = append(names, kv[:i])
		}
	}
	cmd.Env = append(append(os.Environ(), env...), "WSL_UTF8=1", "WSLENV="+strings.Join(names, ":"))
	return cmd
}

// output runs a program on the host and returns its standard output, trimmed.
func (h host) output(ctx context.Context, name string, args ...string) (string, error) {
	b, err := h.command(ctx, "", nil, name, args...).Output()
	return strings.TrimSpace(string(b)), err
}

// signing is what makes one git command sign the commit it creates with Kanbo's key: options for git, and
// environment variables. The zero value changes nothing.
type signing struct{ opts, env []string }

func (s signing) on() bool { return len(s.opts) > 0 }

// signing asks for one commit's worth of signing. Only on this machine: the key is here, and so is the
// program git would have to start (in a distribution or over SSH commits follow the settings there).
func (h host) signing(ctx context.Context, ref string) signing {
	if h.signer == nil || !h.local() {
		return signing{}
	}
	opts, env := h.signer.GitSigning(ctx, ref)
	return signing{opts, env}
}

// gitCmd prepares one git command in dir.
func (h host) gitCmd(ctx context.Context, dir string, sg signing, env []string, args ...string) *exec.Cmd {
	full := append([]string{"-C", dir, "-c", "core.quotepath=false"}, sg.opts...)
	// Never wait for a password on a terminal nobody is looking at.
	return h.command(ctx, "", append(append([]string{"GIT_TERMINAL_PROMPT=0"}, env...), sg.env...), "git", append(full, args...)...)
}

// git runs one git command in dir and returns its standard output.
func (h host) git(ctx context.Context, dir string, args ...string) (string, error) {
	return h.gitWith(ctx, dir, signing{}, args...)
}

// gitSigned is git for a command that creates a commit: where Kanbo has a key of its own, the commit is
// signed with it. ref says what the commit is for (a step, a merge) and goes into the record of the key's uses.
func (h host) gitSigned(ctx context.Context, dir, ref string, args ...string) (string, error) {
	return h.gitWith(ctx, dir, h.signing(ctx, ref), args...)
}

func (h host) gitWith(ctx context.Context, dir string, sg signing, args ...string) (string, error) {
	cmd := h.gitCmd(ctx, dir, sg, nil, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitAll runs one git command and returns everything it printed, which is where git explains a failed merge.
func (h host) gitAll(ctx context.Context, dir string, args ...string) (string, error) {
	return h.gitAllWith(ctx, dir, signing{}, args...)
}

// gitAllSigned is gitAll for a command that creates a commit (see gitSigned).
func (h host) gitAllSigned(ctx context.Context, dir, ref string, args ...string) (string, error) {
	return h.gitAllWith(ctx, dir, h.signing(ctx, ref), args...)
}

func (h host) gitAllWith(ctx context.Context, dir string, sg signing, args ...string) (string, error) {
	cmd := h.gitCmd(ctx, dir, sg, []string{"LC_ALL=C"}, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// git runs one git command on this machine.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return host{}.git(ctx, dir, args...)
}

// isDir reports whether path is a folder on the host.
func (h host) isDir(ctx context.Context, p string) bool {
	if h.local() {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
	}
	return h.command(ctx, "", nil, "test", "-d", p).Run() == nil
}

// under reports whether p lies in one of the folders. Symbolic links are resolved first, so a link inside
// an allowed folder cannot lead out of it.
func (h host) under(ctx context.Context, p string, dirs []string) bool {
	if h.local() {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		for _, d := range dirs {
			if real, err := filepath.EvalSymlinks(d); err == nil {
				d = real
			}
			if store.Under(p, d) {
				return true
			}
		}
		return false
	}
	// Only full Linux paths: a relative one would be read from wherever wsl.exe happens to start.
	paths := []string{}
	for _, d := range append([]string{p}, dirs...) {
		if d = strings.TrimSpace(d); !strings.HasPrefix(d, "/") {
			if len(paths) == 0 {
				return false
			}
			continue
		}
		paths = append(paths, d)
	}
	if len(paths) < 2 {
		return false
	}
	// One call for all of them. Names are told apart exactly: Linux does.
	out, err := h.command(ctx, "", nil, "realpath", append([]string{"-z", "-m", "--"}, paths...)...).Output()
	real := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	if err != nil || len(real) != len(paths) {
		return false
	}
	for _, d := range real[1:] {
		if real[0] == d || strings.HasPrefix(real[0], strings.TrimRight(d, "/")+"/") {
			return true
		}
	}
	return false
}

// removeAll deletes a folder and what is in it.
func (h host) removeAll(ctx context.Context, p string) {
	if h.local() {
		os.RemoveAll(p)
		return
	}
	if strings.HasPrefix(p, "/") {
		h.command(ctx, "", nil, "rm", "-rf", "--", p).Run()
	}
}

// workDir is the folder a step's worktree is put in. On this machine that is under localRoot; in a
// distribution it is under the user's home folder there, where git and the agent reach it quickly.
func (h host) workDir(ctx context.Context, localRoot, stepID string) (string, error) {
	if h.local() {
		return filepath.Join(localRoot, stepID), nil
	}
	home, err := h.output(ctx, "sh", "-c", `printf %s "$HOME"`)
	if err != nil || !strings.HasPrefix(home, "/") {
		return "", errors.New("WSL のホームフォルダが分かりません")
	}
	return path.Join(home, ".kanbo", "worktrees", stepID), nil
}

// clean brings a path git printed into the host's own form.
func (h host) clean(p string) string {
	if h.local() {
		return filepath.FromSlash(p)
	}
	return p
}

// shell names the shell commands are run with, so the agent writes them for it.
func (h host) shell() string {
	switch {
	case !h.local():
		return "bash"
	case runtime.GOOS == "windows":
		return "Windows PowerShell"
	}
	return "sh"
}

// runCommand runs one command line in dir and returns what it printed and how it ended.
// env are extra environment variables, as NAME=value.
func (h host) runCommand(ctx context.Context, dir, command string, env ...string) (output string, exitCode int) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var cmd *exec.Cmd
	pid := ""
	switch {
	case !h.local():
		// A login shell, so that what the user's profile puts on PATH is found. Guarded, so that giving up on
		// it here also ends it there.
		pid = llm.NewPidFile()
		cmd = h.command(ctx, dir, env, "bash", "-lc", llm.GuardedLine, pid, command)
	case runtime.GOOS == "windows":
		// Output as UTF-8, and the command's own failure as the exit code.
		cmd = h.command(ctx, dir, env, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			"[Console]::OutputEncoding=[Text.Encoding]::UTF8\n"+command+"\nif (-not $?) { if ($LASTEXITCODE) { exit $LASTEXITCODE }; exit 1 }")
	default:
		cmd = h.command(ctx, dir, env, "sh", "-c", command)
	}
	cmd.WaitDelay = 5 * time.Second // do not hang on a child that keeps the output open
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if ctx.Err() != nil && pid != "" {
		llm.StopRemote(h.distro, pid)
	}
	output = strings.TrimSpace(strings.ToValidUTF8(out.String(), "?"))
	if r := []rune(output); len(r) > maxOpOutput {
		output = "…" + string(r[len(r)-maxOpOutput:])
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return output, 0
	case ctx.Err() != nil:
		return strings.TrimSpace(output + "\n（時間切れで打ち切りました）"), -1
	case errors.As(err, &exit):
		return output, exit.ExitCode()
	}
	return strings.TrimSpace(output + "\n（実行できませんでした：" + err.Error() + "）"), -1
}

// herdrDir is the folder a repository's steps work in when they run in herdr: one per repository, used
// again by every step, so that the agent's question whether the folder is trusted comes up once.
func (h host) herdrDir(ctx context.Context, localRoot, repoRoot string) (string, error) {
	sum := sha1.Sum([]byte(repoRoot))
	name := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '-'
	}, path.Base(filepath.ToSlash(repoRoot))) + "-" + hex.EncodeToString(sum[:4])
	if h.local() {
		return filepath.Join(localRoot, "herdr", name), nil
	}
	home, err := h.output(ctx, "sh", "-c", `printf %s "$HOME"`)
	if err != nil || !strings.HasPrefix(home, "/") {
		return "", errors.New("WSL のホームフォルダが分かりません")
	}
	return path.Join(home, ".kanbo", "herdr", name), nil
}
