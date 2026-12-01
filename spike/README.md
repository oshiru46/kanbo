# 段階0：スパイク

設計（`secretary.html` の 07 / 開発ロードマップ）の段階0にあたる検証です。本実装の言語（Go）は未導入のため、スクリプトは Windows PowerShell 5.1 で書いています。使い捨て前提です。

## 状況（2026-12-01）

| スパイク | 状況 | 結果 |
|---|---|---|
| 01 Claude CLI のヘッドレス実行とフック通知 | 完了（Windows ローカル） | 成立する |
| 02 分類精度の測定 | 測定基盤は完成、実データでの測定は未実施 | 合成サンプル14件で 14/14 |
| 03 herdr の外部操作手段 | 未着手 | このマシンに WSL が未インストール |
| 04 メール・Teams の取得可否 | 未着手 | 会社のポリシー確認が必要 |

## 01 Claude CLI のヘッドレス実行

実行：`powershell -ExecutionPolicy Bypass -File spike\01-claude-headless\run.ps1`

Claude Code 2.1.333（Windows ネイティブ）で確認した内容：

- `claude -p --output-format stream-json --verbose` で、実行ログを1行1イベントのJSONとして取得できる。PTY は不要。
- 最後の `result` イベントから、セッションID、成否、ターン数、コストを取得できる。
- `--settings <file>` で実行ごとにフックを差し込める。`PostToolUse` と `Stop` のフックが発火し、ペイロードを外部プロセスで受け取れた。
- `--include-hook-events` を付けると、フックの開始と応答が同じストリームにも流れる。
- `claude -p --resume <session id>` で同じセッションを再開でき、前回の文脈を保持していた。
- 所要時間は、ファイル1つを作る実行で約6秒、再開で約2秒。

設計への示唆：

- Windows ローカルの Executor は「`os/exec` で起動し、標準出力の JSON 行を読む」だけで実装できる。
- ヘッドレス実行ではストリームだけで状態が分かるため、フックによる通知は対話セッション（herdr など）の監視用に限ってよい。
- タスクには `session_id` を保存しておけば、人間の回答後に再開できる。

## 02 分類精度の測定

実行：`powershell -ExecutionPolicy Bypass -File spike\02-triage\run-triage.ps1 -Path <messages.jsonl>`

- `prompt.md`：分類の方針（システムプロンプト）
- `schema.json`：出力の JSON Schema（`decision` / `needs_reply` / `title` / `reason`）
- `messages.sample.jsonl`：動作確認用の合成サンプル14件（プロンプトインジェクション1件を含む）
- `results.jsonl`：実行結果（メッセージごとの判定と理由）

入力は1行1メッセージの JSONL です。

```json
{"id":"m01","channel":"Teams","from":"送信者","text":"本文","expected":"task"}
```

`expected` は `task` か `no_task` です。

合成サンプルの結果（モデル `haiku`）：正答 14/14、平均 3.2 秒/件、合計 0.0043 USD。

この数字は基盤が動くことの確認であり、精度の評価ではありません。サンプルは判定しやすい文面を私が作ったものです。段階0の完了には、実際の過去メッセージ50件での測定が必要です。

## 残っている作業

1. 実際の過去メッセージ50件に正解ラベルを付け、`spike\02-triage\messages.jsonl` として保存して測定する。迷う文面（依頼か共有か曖昧なもの、自分宛てか全体宛てか曖昧なもの）を意識して含める。
2. WSL とディストリビューションを導入し、herdr の外部操作手段を確認する。あわせて `wsl.exe` 経由で 01 と同じ検証を行う。
3. メール・Teams の取得手段と、会社のポリシー上の可否を確認する。
4. Go を導入する（段階1の前提）。
