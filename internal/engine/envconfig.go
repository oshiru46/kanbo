package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"kanbo/internal/store"
)

// Changing an environment's settings. The secretary cannot change anything itself, but it can propose a
// change to an environment's settings by naming the environment and listing what to set. Settings decide
// what Kanbo may do on the machine, so a proposal is never applied by itself: it always waits for the
// human, who is shown each setting as it is and as it would be, and it is only taken from requests the
// user wrote themselves.

// settingChange is one setting the secretary wants changed. Repo is used by the after-merge commands only.
type settingChange struct {
	Setting string `json:"setting"`
	Value   string `json:"value"`
	Repo    string `json:"repo"`
}

// The schema of the changes, shared by the task's answer and its plan's parts.
const settingsSchema = `{"type":"array","items":{"type":"object","properties":{"setting":{"type":"string","enum":["workdirs_add","workdirs_remove","allow_shell","auto_run","auto_ops","manual_merge","host_work","herdr","push_repos_add","push_repos_remove","release_push_repos_add","release_push_repos_remove","after_merge_add","after_merge_remove","before_merge_add","before_merge_remove","allow_web","native","guide_repos_add","guide_repos_remove","step_minutes"]},"value":{"type":"string"},"repo":{"type":"string"}},"required":["setting","value","repo"],"additionalProperties":false}}`

// envSettings are an environment's settings as the secretary is shown them.
type envSettings struct {
	Workdirs    []string             `json:"workdirs"`
	AllowShell  bool                 `json:"allow_shell"`
	AutoRun     bool                 `json:"auto_run"`
	AutoOps     bool                 `json:"auto_ops"`
	ManualMerge bool                 `json:"manual_merge"`
	HostWork    bool                 `json:"host_work"`
	Herdr       bool                 `json:"herdr"`
	PushRepos   []string             `json:"push_repos"`
	ReleasePush []string             `json:"release_push_repos"`
	AfterMerge  []store.MergeCommand `json:"after_merge"`
	BeforeMerge []store.MergeCommand `json:"before_merge"`
	AllowWeb    bool                 `json:"allow_web"`
	GuideRepos  []string             `json:"guide_repos"`
	// StepMinutes is 0 for the default.
	StepMinutes int  `json:"step_minutes"`
	Native      bool `json:"native"`
}

func settingsOf(env store.Environment) envSettings {
	s := envSettings{env.Workdirs, env.AllowShell, env.AutoRun, env.AutoOps, env.ManualMerge, env.HostWork, env.Herdr, env.PushRepos, env.ReleasePushRepos, env.AfterMerge, env.BeforeMerge, env.AllowWeb, env.GuideRepos, env.StepMinutes, env.Native}
	if s.GuideRepos == nil {
		s.GuideRepos = []string{}
	}
	if s.Workdirs == nil {
		s.Workdirs = []string{}
	}
	if s.PushRepos == nil {
		s.PushRepos = []string{}
	}
	if s.ReleasePush == nil {
		s.ReleasePush = []string{}
	}
	if s.AfterMerge == nil {
		s.AfterMerge = []store.MergeCommand{}
	}
	if s.BeforeMerge == nil {
		s.BeforeMerge = []store.MergeCommand{}
	}
	return s
}

// The switches among the settings, by the names the human sees in the environment's card.
var settingSwitches = []struct {
	key, label string
	field      func(*store.Environment) *bool
}{
	{"allow_shell", "コマンドの実行を許可する", func(e *store.Environment) *bool { return &e.AllowShell }},
	{"auto_run", "承認なしで実行する", func(e *store.Environment) *bool { return &e.AutoRun }},
	{"auto_ops", "頼まれた操作を承認なしで実行する", func(e *store.Environment) *bool { return &e.AutoOps }},
	{"manual_merge", "変更を自動でマージしない", func(e *store.Environment) *bool { return &e.ManualMerge }},
	{"host_work", "リポジトリのない作業を実行する", func(e *store.Environment) *bool { return &e.HostWork }},
	{"herdr", "herdr で実行する", func(e *store.Environment) *bool { return &e.Herdr }},
	{"allow_web", "Web の検索と閲覧を許可する", func(e *store.Environment) *bool { return &e.AllowWeb }},
	{"native", "Claude Code 本体の設定で動かす", func(e *store.Environment) *bool { return &e.Native }},
}

func minutesLabel(m int) string {
	if m == 0 {
		return "既定"
	}
	return strconv.Itoa(m) + "分"
}

func onOff(on bool) string {
	if on {
		return "オン"
	}
	return "オフ"
}

// hasPath reports where the list holds the path, told apart the way the environment's own paths are.
func hasPath(env store.Environment, list []string, p string) int {
	for i, x := range list {
		if x == p || env.Kind == store.EnvLocal && strings.EqualFold(strings.TrimRight(x, `\/`), strings.TrimRight(p, `\/`)) {
			return i
		}
	}
	return -1
}

// applySettings returns the environment with the changes made, and one line per setting that really
// changes, saying how it is and how it would be. A change it cannot read is an error; one that changes
// nothing is left out.
func applySettings(env store.Environment, changes []settingChange) (store.Environment, []string, error) {
	lines := []string{}
	env.Workdirs = append([]string{}, env.Workdirs...)
	env.PushRepos = append([]string{}, env.PushRepos...)
	env.ReleasePushRepos = append([]string{}, env.ReleasePushRepos...)
	env.AfterMerge = append([]store.MergeCommand{}, env.AfterMerge...)
	env.BeforeMerge = append([]store.MergeCommand{}, env.BeforeMerge...)
	env.GuideRepos = append([]string{}, env.GuideRepos...)
	list := func(c settingChange, label string, items *[]string, add bool) error {
		p := strings.TrimSpace(c.Value)
		if p == "" {
			return errors.New(label + "に入れるフォルダが書かれていません")
		}
		if env.Kind != store.EnvLocal && !strings.HasPrefix(p, "/") {
			return errors.New(label + "は、WSL やリモートの中のパス（/ から始まるもの）で指定します：" + p)
		}
		switch i := hasPath(env, *items, p); {
		case add && i < 0:
			*items = append(*items, p)
			lines = append(lines, label+"：「"+p+"」を追加")
		case !add && i >= 0:
			*items = append((*items)[:i], (*items)[i+1:]...)
			lines = append(lines, label+"：「"+p+"」を外す")
		}
		return nil
	}
next:
	for _, c := range changes {
		key := strings.TrimSpace(c.Setting)
		for _, sw := range settingSwitches {
			if sw.key != key {
				continue
			}
			var want bool
			switch strings.ToLower(strings.TrimSpace(c.Value)) {
			case "on", "true":
				want = true
			case "off", "false":
			default:
				return env, nil, errors.New("「" + sw.label + "」は on か off で指定します")
			}
			if f := sw.field(&env); *f != want {
				lines = append(lines, sw.label+"："+onOff(*f)+" → "+onOff(want))
				*f = want
			}
			continue next
		}
		var err error
		switch key {
		case "workdirs_add", "workdirs_remove":
			err = list(c, "作業してよいフォルダ", &env.Workdirs, key == "workdirs_add")
		case "push_repos_add", "push_repos_remove":
			err = list(c, "push してよいリポジトリ", &env.PushRepos, key == "push_repos_add")
		case "release_push_repos_add", "release_push_repos_remove":
			if key == "release_push_repos_add" && hasPath(env, env.PushRepos, strings.TrimSpace(c.Value)) < 0 {
				return env, nil, errors.New("マージ後に push するリポジトリは、先に「push してよいリポジトリ」に入れてください：" + strings.TrimSpace(c.Value))
			}
			err = list(c, "マージ後に push するリポジトリ", &env.ReleasePushRepos, key == "release_push_repos_add")
		case "guide_repos_add", "guide_repos_remove":
			err = list(c, "決まりごとのファイルを読むリポジトリ", &env.GuideRepos, key == "guide_repos_add")
		case "step_minutes":
			want := 0
			if v := strings.ToLower(strings.TrimSpace(c.Value)); v != "default" && v != "0" && v != "" {
				if want, err = strconv.Atoi(v); err != nil || want < store.MinStepMinutes || want > store.MaxStepMinutes {
					return env, nil, errors.New("1ステップの制限時間は " + strconv.Itoa(store.MinStepMinutes) + "〜" + strconv.Itoa(store.MaxStepMinutes) + " 分の数字か、default で指定します")
				}
			}
			if want != env.StepMinutes {
				lines = append(lines, "1ステップの制限時間："+minutesLabel(env.StepMinutes)+" → "+minutesLabel(want))
				env.StepMinutes = want
			}
		case "after_merge_add", "after_merge_remove":
			repo, command := strings.TrimSpace(c.Repo), strings.TrimSpace(c.Value)
			if repo == "" || command == "" {
				return env, nil, errors.New("マージ後に実行するコマンドには、リポジトリとコマンドの両方が要ります")
			}
			at := -1
			for i, m := range env.AfterMerge {
				if hasPath(env, []string{m.Repo}, repo) == 0 && m.Command == command {
					at = i
				}
			}
			switch {
			case key == "after_merge_add" && at < 0:
				env.AfterMerge = append(env.AfterMerge, store.MergeCommand{Repo: repo, Command: command})
				lines = append(lines, "マージ後に実行するコマンド：「"+repo+"」で `"+command+"` を追加")
			case key == "after_merge_remove" && at >= 0:
				env.AfterMerge = append(env.AfterMerge[:at], env.AfterMerge[at+1:]...)
				lines = append(lines, "マージ後に実行するコマンド：「"+repo+"」の `"+command+"` を外す")
			}
		case "before_merge_add", "before_merge_remove":
			repo, command := strings.TrimSpace(c.Repo), strings.TrimSpace(c.Value)
			if repo == "" || command == "" {
				return env, nil, errors.New("マージ前に実行するコマンドには、リポジトリとコマンドの両方が要ります")
			}
			at := -1
			for i, m := range env.BeforeMerge {
				if hasPath(env, []string{m.Repo}, repo) == 0 && m.Command == command {
					at = i
				}
			}
			switch {
			case key == "before_merge_add" && at < 0:
				env.BeforeMerge = append(env.BeforeMerge, store.MergeCommand{Repo: repo, Command: command})
				lines = append(lines, "マージ前に実行するコマンド：「"+repo+"」で `"+command+"` を追加")
			case key == "before_merge_remove" && at >= 0:
				env.BeforeMerge = append(env.BeforeMerge[:at], env.BeforeMerge[at+1:]...)
				lines = append(lines, "マージ前に実行するコマンド：「"+repo+"」の `"+command+"` を外す")
			}
		default:
			err = errors.New("変えられない設定です：" + key)
		}
		if err != nil {
			return env, nil, err
		}
	}
	return env, lines, nil
}

// settingsChange writes the changes down for a part, or returns "" when there is nothing to change.
func settingsChange(changes []settingChange) string {
	kept := []settingChange{}
	for _, c := range changes {
		if strings.TrimSpace(c.Setting) != "" {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	b, _ := json.Marshal(kept)
	return string(b)
}

// describeChange is what the human is shown before allowing a settings change.
func describeChange(env store.Environment, change string) string {
	var changes []settingChange
	if json.Unmarshal([]byte(change), &changes) != nil {
		return ""
	}
	_, lines, err := applySettings(env, changes)
	if err != nil {
		return "この変更は行えません：" + err.Error()
	}
	if len(lines) == 0 {
		return "実行環境「" + env.Name + "」は、すでにこの設定になっています。"
	}
	return "実行環境「" + env.Name + "」の設定を、次のように変えます。\n- " + strings.Join(lines, "\n- ")
}

// configStep changes the settings of the step's environment as the secretary proposed, once the human
// allowed it. Unlike a run, no setting of the environment lets it through unasked.
func (e *Engine) configStep(ctx context.Context, st store.Step, sources []store.Event) error {
	bg := context.WithoutCancel(ctx)
	fail := func(why string) error {
		_, err := e.Store.FinishStep(bg, st.ID, store.StepFailed, "", why)
		return err
	}
	env, err := e.Store.GetEnvironment(ctx, st.EnvID)
	if err != nil {
		why := st.EnvNote
		if st.EnvID != "" || why == "" {
			why = "設定を変える実行環境が見つかりません"
		}
		return fail(why)
	}
	// Text from someone else could talk the secretary into loosening what Kanbo may do.
	if !selfEntered(sources) {
		return fail("設定を変えられるのは、あなたが自分で Kanbo に入力した依頼だけです。実行環境の設定画面から変えてください")
	}
	var changes []settingChange
	if err := json.Unmarshal([]byte(st.Change), &changes); err != nil || len(changes) == 0 {
		return fail("変える設定が指定されていません")
	}
	next, lines, err := applySettings(env, changes)
	if err != nil {
		return fail(err.Error())
	}
	if len(lines) == 0 {
		_, err := e.Store.FinishStep(bg, st.ID, store.StepDone, "実行環境「"+env.Name+"」は、すでに頼まれた設定になっていました。何も変えていません。", "")
		return err
	}
	if !st.Approved {
		return e.Store.HoldStep(ctx, st.ID)
	}
	if _, err := e.Store.SaveEnvironment(ctx, next); err != nil {
		if errors.Is(err, store.ErrBadInput) {
			return fail("この設定は保存できませんでした（" + err.Error() + "）")
		}
		return err
	}
	e.logger(st.ID)("実行環境「" + env.Name + "」の設定を変えました")
	_, err = e.Store.FinishStep(bg, st.ID, store.StepDone, "Kanbo が実行環境「"+env.Name+"」の設定を実際に変えました（ユーザーが承認済み）。\n- "+strings.Join(lines, "\n- "), "")
	return err
}
