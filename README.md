# Kanbo

個人向けAI秘書。設計は `secretary.html`、段階0の検証結果は `spike/README.md` にあります。

現在は段階1（手動入力 → 分類 → タスク化 → 調査 → 返信案 → 承認）です。

## 起動

Go と、Claude CLI か Codex CLI の少なくとも一方（PATH が通っていること）が必要です。

```powershell
go build -o bin\kanbo.exe .\cmd\kanbo
.\bin\kanbo.exe
```

ブラウザで http://127.0.0.1:8787 を開きます。データは `data\kanbo.db` に保存されます。

| オプション | 既定値 | 内容 |
|---|---|---|
| `-port` | `8787` | 待ち受けポート（ループバックのみ） |
| `-db` | `data\kanbo.db` | SQLite のファイル |
| `-triage-agent` | `claude:haiku` | 受信の分類に使うエージェントの初期値 |
| `-work-agent` | `claude:sonnet` | 調査と返信案に使うエージェントの初期値 |

## エージェント

秘書の頭脳として、Claude CLI と Codex CLI を切り替えて使えます。指定は `claude:sonnet` のような「種類:モデル」、または `codex` のような種類だけ（CLI の既定モデル）です。

- 既定のエージェントは、画面の「エージェント設定」で用途ごとに選びます。
- メッセージを渡すとき、またはやり直すときに、そのタスクだけ別のエージェントを指定できます。
- Kanbo はログイン情報を保存しません。各 CLI に、Kanbo を動かすのと同じ Windows ユーザーでログインしておきます（`claude auth login`、`codex login`）。
- ログイン状態は「エージェント設定」に表示されます。

## テスト

```powershell
go test ./...
```

モデルを呼ばずに、状態遷移、ジョブの再試行とリース、重複排除、HTTP のガードを確認します。

## 構成

| 場所 | 役割 |
|---|---|
| `cmd/kanbo` | エントリポイント。サーバーとワーカーを1プロセスで起動 |
| `internal/store` | SQLite。イベント、タスク、ジョブ、判断の記録、状態遷移の検証 |
| `internal/engine` | Secretary Engine。ジョブを取り出して分類・調査を実行。プロンプトは `prompts/` |
| `internal/llm` | Provider。Claude CLI と Codex CLI の非対話実行、指定による振り分け |
| `internal/server` | HTTP API、変更通知（SSE） |
| `web/static` | 固定3ペインのUI（バイナリに埋め込み） |

## 段階1の制限

- 秘書は検索などの道具を持たず、モデル自身の知識だけで調査します。
- 承認しても返信は送信されません。
- 認証はありません。ループバックのみで待ち受け、他サイトからのリクエストを拒否しています。
- UI は素の HTML/JS です（設計の Svelte 化は Composable UI の段階で行う想定）。
