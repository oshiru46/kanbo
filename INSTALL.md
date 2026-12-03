# Kanbo の導入手順（AI エージェント向け）

この文書は、ユーザーからこのリポジトリの URL を渡されて「これを導入して」と頼まれた AI エージェントが読む手順書です。上から順に実行してください。人間が自分で導入する場合も同じ手順で動きます。

Kanbo は個人向けの AI 秘書です。1つの実行ファイルが、ユーザーの PC の中だけで HTTP サーバーとして動き、ブラウザから使います。何ができるかは `README.md` にあります。

## 完了の条件

次の3つがそろったら導入完了です。

1. `http://127.0.0.1:8787/api/agents` が 200 を返す。
2. その応答の `agents` に、`installed` と `logged_in` がどちらも `true` のものが1つ以上ある。
3. ユーザーに「報告すること」（最後の節）を伝えた。

## 守ること

- **対応しているのは Windows です。** 動作を確認したのは Windows 11 だけです。それ以外の OS なら、作業を始める前にユーザーにそう伝えてください（通知は Windows でしか出ません）。
- **ログインを代わりに行わない。** Claude CLI と Codex CLI のログインはブラウザでの操作が必要です。ユーザーに頼んでください。Kanbo はログイン情報を保存しません。
- **`data` フォルダを消さない、上書きしない。** ユーザーのタスクと記憶がすべて入っています。
- **設定を変えない。** 導入で行うのは起動までです。実行環境の設定（承認なしで実行する、コマンドの実行を許可する、など）は既定のままにし、変えるかどうかはユーザーに任せます。
- **外から届くようにしない。** Kanbo には認証がなく、`127.0.0.1` だけで待ち受けます。ポートの転送や公開はしないでください。
- **管理者権限は不要です。**

コマンドは PowerShell 用です。

## 1. すでに入っていないか確かめる

```powershell
try { (Invoke-WebRequest http://127.0.0.1:8787/api/agents -UseBasicParsing -TimeoutSec 3).StatusCode } catch { "not running" }
```

- `200` が返ったら、Kanbo はすでに動いています。新しく入れず、ユーザーに伝えてください。更新を頼まれている場合は「更新するとき」の節へ進みます。
- `not running` なら次へ進みます。

## 2. 必要なものを確かめる

```powershell
git --version
go version
claude --version
codex --version
```

| 必要なもの | 条件 | ないとき |
|---|---|---|
| Git | 入っている | `winget install --id Git.Git -e` |
| Go | 1.21 以上（必要な版は初回のビルド時に自動で取得されます） | `winget install --id GoLang.Go -e` |
| Claude CLI か Codex CLI | どちらか一方が入っていて、ログイン済み | 公式の手順で入れる。どちらを使うか分からなければユーザーに聞く |

- インストールした直後は PATH が反映されていません。新しいシェルを開いてから確かめ直してください。
- Claude CLI にログインしているかどうかは `claude auth status` で分かります。していなければ、ユーザーに `claude auth login`（Codex は `codex login`）を実行してもらってください。Kanbo を動かすのと同じ Windows ユーザーで行います。
- Codex CLI は、入れ方によっては `codex` という名前で呼べないことがあります（winget で入れた場合など）。Kanbo は自分で探すので、`codex --version` が失敗しても先へ進んでかまいません。入っているか、ログインしているかの最終的な判定は手順5で行います。
- 両方入っていれば両方使えます。既定は Claude です。Claude がない場合は手順4の注を見てください。

## 3. 取得してビルドする

置き場所は、ユーザーが指定した場所にします。指定がなければ `$HOME\kanbo` にします。データもこのフォルダの下（`data`）に保存されるので、あとで消されない場所を選んでください。

```powershell
git clone <このリポジトリの URL> "$HOME\kanbo"
Set-Location "$HOME\kanbo"
go build -o bin\kanbo.exe .\cmd\kanbo
```

`go build` が何も出力せずに終われば成功です。初回は依存の取得に数分かかることがあります。

## 4. 起動する

エージェントのセッションが終わっても動き続けるように、切り離して起動します。

```powershell
Set-Location "$HOME\kanbo"
New-Item -ItemType Directory -Force data | Out-Null
Start-Process -FilePath "$PWD\bin\kanbo.exe" -WorkingDirectory $PWD -WindowStyle Hidden -RedirectStandardError "$PWD\data\kanbo.log"
```

- 作業フォルダは必ずリポジトリのフォルダにします。データベース（`data\kanbo.db`）は作業フォルダからの相対パスで決まります。
- ログは `data\kanbo.log` に出ます。
- ポート 8787 が他のプログラムに使われているときは、`-ArgumentList '-port','8788'` を足して別のポートで起動し、以降の URL も読み替えてください。
- Claude CLI がなく Codex だけのときは、`-ArgumentList '-triage-agent','codex','-work-agent','codex'` を足してください。

## 5. 確かめる

```powershell
$r = $null
foreach ($i in 1..20) {
  try { $r = Invoke-RestMethod http://127.0.0.1:8787/api/agents -TimeoutSec 2; break } catch { Start-Sleep -Milliseconds 500 }
}
$r.agents | Format-Table id, installed, logged_in, login_command
```

- 表が出て、`installed` と `logged_in` がどちらも `True` の行が1つ以上あれば成功です。
- 表が出ないときは、起動に失敗しています。`data\kanbo.log` の末尾を読んでください。よくある原因は次の2つです。
  - `no agent CLI found`：Claude CLI も Codex CLI も PATH にない。手順2に戻る。
  - `bind` を含むエラー：ポートが使われている。手順4の注を見る。
- `logged_in` が `False` のときは、その行の `login_command` をユーザーに実行してもらってください。Kanbo の再起動は不要です。

確認のために、タスクを登録したりテスト通知を送ったりする必要はありません（ユーザーのデータと画面に残ります）。

## 6. 報告すること

ユーザーに次のことを伝えてください。

- 開く場所：http://127.0.0.1:8787 （ブラウザで開く）
- 入れた場所と、データの場所（`<入れた場所>\data`）
- 使えるエージェント（手順5の表で `logged_in` が `True` のもの）。ログインが必要なものがあれば、そのコマンド
- **PC を再起動すると Kanbo は止まります。** 自動では起動しません。手順4のコマンドでもう一度起動します
- 止め方（下の節）
- コーディングの作業をさせるには、画面上部の「実行環境」で「作業してよいフォルダ」を登録する必要があること（`README.md` の「コーディングのステップの実行」）。これは導入では設定していないこと

## 止めるとき

このフォルダから起動した Kanbo だけを止めます。

```powershell
$exe = (Resolve-Path "$HOME\kanbo\bin\kanbo.exe").Path
Get-Process kanbo -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe } | Stop-Process
```

## 更新するとき

止めて、取得して、ビルドして、起動します。データはそのまま引き継がれます（データベースの形式は起動時に自動で更新されます）。

```powershell
Set-Location "$HOME\kanbo"
$exe = (Resolve-Path bin\kanbo.exe).Path
Get-Process kanbo -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe } | Stop-Process
git pull --ff-only
go build -o bin\kanbo.exe .\cmd\kanbo
Start-Process -FilePath "$PWD\bin\kanbo.exe" -WorkingDirectory $PWD -WindowStyle Hidden -RedirectStandardError "$PWD\data\kanbo.log"
```

- `git pull --ff-only` が失敗するのは、フォルダに手元の変更があるときです。変更を捨てたり上書きしたりせず、ユーザーに伝えてください。
- 起動のときに付けていた引数（`-port` など）があれば、同じものを付けます。
- 起動したら、手順5で確かめます。

## 取り除くとき

「止めるとき」の手順で止めてから、フォルダを削除します。`data` フォルダにはユーザーのタスクと記憶が入っているので、**削除の前に必ずユーザーに確認してください。** フォルダの外には何も書き込んでいません（レジストリ、サービス、スタートアップの登録はありません）。
