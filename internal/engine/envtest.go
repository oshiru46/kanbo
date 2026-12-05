package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

// Testing an environment: looking at everything a coding step needs there (on this machine, or inside the
// WSL distribution), and then letting the agent really read and write a file in a scratch folder, the same
// way a step would start it. The environment need not be saved; what is tested is what the caller passes.

const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "fail"
	checkSkip = "skip"
)

const envTestPrompt = `これは接続確認です。作業フォルダにある kanbo-test.txt を読み、書かれている文字列をそのまま token に入れてください。次に、同じ文字列を内容とするファイル kanbo-reply.txt を作業フォルダに作ってください。ほかのことはしないでください。`

const envTestSchema = `{"type":"object","properties":{"token":{"type":"string"}},"required":["token"],"additionalProperties":false}`

// TestEnvironment reports, check by check, whether coding steps can run in env. agents is the login state
// of the installed agent CLIs. The last check starts the agent once, which takes a while and costs a call.
func (e *Engine) TestEnvironment(ctx context.Context, env store.Environment, agents []llm.Status) []store.EnvCheck {
	var out []store.EnvCheck
	add := func(name, status, detail string) {
		out = append(out, store.EnvCheck{Name: name, Status: status, Detail: detail})
	}

	h, where := hostOf(env), "このPC"
	if env.Kind == store.EnvWSL {
		// Everything below is looked at inside the distribution: that is where the steps run.
		c := wslDistro(ctx, env.Target)
		if out = append(out, c); c.Status != checkOK {
			return out
		}
		where = "WSL（" + env.Target + "）"
	}
	if env.Kind == store.EnvRemote {
		c := sshHost(ctx, env.Target)
		if out = append(out, c); c.Status != checkOK {
			return out
		}
		where = "リモート（" + env.Target + "）"
	}

	spec := env.Agent
	if spec == "" {
		spec = e.agent(ctx, store.SettingWorkAgent, e.WorkModel)
	}
	agentOK := false
	id, _ := llm.ParseSpec(spec)
	var found *llm.Status
	for i := range agents {
		if agents[i].ID == id {
			found = &agents[i]
		}
	}
	if found != nil && !h.local() {
		// The CLI that counts is the one in the distribution, with its own login.
		in := *found
		in.Installed, in.LoggedIn, in.Detail = false, false, ""
		if id == "claude" {
			in.Installed, in.LoggedIn, in.Detail = llm.ClaudeStatusIn(ctx, h.distro)
		}
		found = &in
	}
	switch {
	case e.Coder == nil || e.WorkRoot == "":
		add("エージェント", checkFail, "この Kanbo では実行が有効になっていません。")
	case !h.local() && id != "claude":
		add("エージェント", checkFail, "「"+spec+"」は WSL やリモートの中ではまだ動かせません（対応しているのは Claude です）。")
	case found == nil || !found.Installed:
		add("エージェント", checkFail, "「"+spec+"」の CLI が"+where+"に見つかりません。")
	case !e.Coder.CanCode(spec):
		add("エージェント", checkFail, "「"+spec+"」はファイルの変更にまだ対応していません（対応しているのは Claude です）。")
	case !found.LoggedIn:
		add("エージェント", checkFail, "「"+spec+"」は"+where+"でログインしていません。"+where+"のターミナルで "+found.LoginCommand+" を実行してください。")
	default:
		agentOK = true
		add("エージェント", checkOK, spec+"（"+found.Detail+"）")
	}

	if v, err := h.output(ctx, "git", "--version"); err != nil {
		add("git", checkFail, "git が"+where+"に見つかりません。作業用ブランチを作れないので、ステップは実行されません。")
	} else {
		add("git", checkOK, v)
	}
	if !h.local() {
		// A fresh distribution has no name and address for commits, and git then refuses to commit.
		if _, err := h.output(ctx, "git", "var", "GIT_AUTHOR_IDENT"); err != nil {
			add("git の名前とメール", checkWarn, "コミットに使う名前とメールが、"+where+"の git に設定されていません。"+where+"のターミナルで git config --global user.name と git config --global user.email を設定してください（リポジトリごとに設定してあれば、そのリポジトリでは実行できます）。")
		} else {
			add("git の名前とメール", checkOK, "コミットに使う名前とメールがあります。")
		}
	}
	if env.Herdr {
		// Steps run in herdr only while its server is up; otherwise they run headless.
		switch installed, running, version := e.herdrStatus(ctx, h.distro); {
		case !installed:
			add("herdr", checkWarn, "herdr が"+where+"に見つかりません。「herdr で実行する」はオンですが、ステップは画面なしで実行されます。")
		case !running:
			add("herdr", checkWarn, version+" は入っていますが、起動していません。"+where+"のターミナルで herdr を起動しておくと、ステップが herdr で実行されます。今のままでは画面なしで実行されます。")
		default:
			add("herdr", checkOK, version+"（起動中）。ステップは herdr の作業場所で実行されます。")
		}
	}

	dirs := 0
	for _, d := range env.Workdirs {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		dirs++
		name := "作業してよいフォルダ " + d
		exists, isDir, repos := h.folder(ctx, d)
		switch {
		case !h.local() && !strings.HasPrefix(d, "/"):
			add(name, checkFail, "WSL やリモートでは、その中のパス（/ で始まる）で指定してください。Windows のフォルダは /mnt/c/… の形になります。")
		case !exists:
			add(name, checkFail, "見つかりません。")
		case !isDir:
			add(name, checkFail, "フォルダではありません。")
		case repos == 0:
			add(name, checkWarn, "git のリポジトリが見つかりません（このフォルダ自体と、その直下を調べました）。")
		default:
			add(name, checkOK, fmt.Sprintf("git のリポジトリが %d 個あります。", repos))
		}
	}
	if dirs == 0 {
		add("作業してよいフォルダ", checkFail, "登録されていません。リポジトリがこのフォルダの下にあるステップだけが実行されるので、今のままでは何も実行されません。")
	}

	if !agentOK {
		add("エージェントを動かす", checkSkip, "エージェントが使えないので、試していません。")
		return out
	}
	status, detail := e.tryAgent(ctx, h, spec)
	add("エージェントを動かす", status, detail)
	return out
}

// folder looks at a folder on the host: whether it is there, whether it is a folder, and how many git
// repositories are at it or directly under it.
func (h host) folder(ctx context.Context, dir string) (exists, isDir bool, repos int) {
	if !h.local() {
		out, _ := h.output(ctx, "sh", "-c", `[ -e "$1" ] || { echo missing; exit; }; [ -d "$1" ] || { echo file; exit; }
[ -e "$1/.git" ] && { echo 1; exit; }; n=0; for d in "$1"/*/.git "$1"/.[!.]*/.git; do [ -e "$d" ] && n=$((n+1)); done; echo $n`, "sh", dir)
		switch out {
		case "", "missing":
			return false, false, 0
		case "file":
			return true, false, 0
		}
		repos, _ = strconv.Atoi(out)
		return true, true, repos
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return false, false, 0
	}
	if !fi.IsDir() {
		return true, false, 0
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return true, true, 1
	}
	entries, _ := os.ReadDir(dir)
	for _, en := range entries {
		if !en.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, en.Name(), ".git")); err == nil {
			repos++
		}
	}
	return true, true, repos
}

// tempDir makes an empty folder on the host and returns it and how to remove it again.
func (h host) tempDir(ctx context.Context, prefix string) (dir string, remove func(), err error) {
	if h.local() {
		if dir, err = os.MkdirTemp("", prefix); err != nil {
			return "", nil, err
		}
		return dir, func() { os.RemoveAll(dir) }, nil
	}
	if dir, err = h.output(ctx, "mktemp", "-d", "/tmp/"+prefix+"XXXXXX"); err != nil || !strings.HasPrefix(dir, "/tmp/") {
		return "", nil, errors.New("WSL またはリモートの中に一時フォルダを作れませんでした")
	}
	return dir, func() { h.removeAll(context.WithoutCancel(ctx), dir) }, nil
}

// scratch makes an empty folder on the host holding one file, and returns the folder, how to read a file
// in it back and how to remove it.
func (h host) scratch(ctx context.Context, name, content string) (dir string, read func(name string) (string, error), remove func(), err error) {
	if dir, remove, err = h.tempDir(ctx, "kanbo-envtest-"); err != nil {
		return "", nil, nil, err
	}
	if h.local() {
		read = func(name string) (string, error) {
			b, err := os.ReadFile(filepath.Join(dir, name))
			return strings.TrimSpace(string(b)), err
		}
		return dir, read, remove, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
	}
	read = func(name string) (string, error) { return h.output(ctx, "cat", path.Join(dir, name)) }
	return dir, read, remove, h.command(ctx, "", nil, "sh", "-c", `printf %s "$1" > "$2"`, "sh", content, path.Join(dir, name)).Run()
}

// agentShell names the shell the agent's own command tool uses on the host, with what it needs to know to
// reach the rest of the machine from it.
func (h host) agentShell() string {
	if h.local() && runtime.GOOS == "windows" {
		return `bash（Git Bash）。Windows のコマンドや設定は powershell.exe -NoProfile -Command "…" で実行できます`
	}
	return "bash"
}

// tryAgent starts the agent the way a coding step does, in a scratch folder on the host, and checks that it
// read the file there and wrote another one.
func (e *Engine) tryAgent(ctx context.Context, h host, spec string) (status, detail string) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return checkFail, err.Error()
	}
	token := hex.EncodeToString(raw)
	dir, read, remove, err := h.scratch(ctx, "kanbo-test.txt", token+"\n")
	if remove != nil {
		defer remove()
	}
	if err != nil {
		return checkFail, "作業用のフォルダを用意できませんでした：" + err.Error()
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	start := time.Now()
	resp, err := e.Coder.Code(ctx, llm.CodeRequest{
		Request: llm.Request{System: envTestPrompt, Input: "接続確認を始めてください。", Schema: envTestSchema, Model: spec}, Dir: dir, Distro: h.distro})
	if err != nil {
		return checkFail, "エージェントを起動できなかったか、途中で失敗しました：" + err.Error()
	}
	var got struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(resp.JSON, &got); err != nil || strings.TrimSpace(got.Token) != token {
		return checkFail, "エージェントは答えましたが、作業フォルダのファイルを読めていません。"
	}
	if reply, err := read("kanbo-reply.txt"); err != nil || strings.TrimSpace(reply) != token {
		return checkFail, "エージェントはファイルを読めましたが、作業フォルダにファイルを書けていません。"
	}
	return checkOK, fmt.Sprintf("エージェントが起動し、作業フォルダでファイルを読み書きできました（%d秒）。", int(time.Since(start).Seconds()+0.5))
}

// wslDistro says whether the WSL distribution is there to run steps in.
func wslDistro(ctx context.Context, target string) store.EnvCheck {
	const name = "WSL のディストリビューション"
	fail := func(detail string) store.EnvCheck {
		return store.EnvCheck{Name: name, Status: checkFail, Detail: detail}
	}
	if target = strings.TrimSpace(target); target == "" {
		return fail("ディストリビューションの名前を入れてください。")
	}
	if _, err := exec.LookPath("wsl.exe"); err != nil {
		return fail("wsl.exe がこのPCに見つかりません。")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wsl.exe", "-l", "-q")
	// Without this, wsl.exe prints its own messages in UTF-16.
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	list, err := cmd.Output()
	found, all := hasDistro(strings.ReplaceAll(string(list), "\x00", ""), target)
	switch {
	case err != nil || len(all) == 0:
		return fail("WSL が使えないか、ディストリビューションが1つも入っていません。")
	case !found:
		return fail("「" + target + "」が見つかりません。入っているのは：" + strings.Join(all, "、"))
	}
	// It is listed; now see that a program really starts in it.
	if _, err := (host{distro: target}).output(ctx, "true"); err != nil {
		return fail("「" + target + "」を起動できませんでした。")
	}
	return store.EnvCheck{Name: name, Status: checkOK, Detail: target}
}

// hasDistro reports whether the output of "wsl -l -q" lists target, and what it lists.
func hasDistro(list, target string) (found bool, all []string) {
	for _, line := range strings.Split(list, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			all = append(all, line)
			found = found || strings.EqualFold(line, strings.TrimSpace(target))
		}
	}
	return found, all
}

// sshHost says whether an SSH host can be reached without asking anything: that is how steps start there.
func sshHost(ctx context.Context, target string) store.EnvCheck {
	const name = "SSH の接続"
	fail := func(detail string) store.EnvCheck {
		return store.EnvCheck{Name: name, Status: checkFail, Detail: detail}
	}
	if strings.TrimSpace(target) == "" || strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\r\n") {
		return fail("接続先が正しくありません。~/.ssh/config のホスト名（または user@host）を指定してください。")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		return fail("ssh コマンドがこのPCに見つかりません。")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := h2(target).command(ctx, "", nil, "true").Run(); err != nil {
		return fail("接続できませんでした。パスワードや確認の入力なしで入れるよう（鍵認証、ssh-agent、~/.ssh/config）設定してください。")
	}
	return store.EnvCheck{Name: name, Status: checkOK, Detail: "接続できました。"}
}

func h2(target string) host { return host{distro: llm.SSHTarget(target)} }
