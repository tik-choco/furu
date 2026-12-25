# furu

`furu` は Claude Code、Codex または Google Antigravity CLI（`agy`）を Orchestrator として起動する Go 製の CLI です。司令塔は MCP の `delegate` で Codex・Claude・agy の worker に作業を委譲できます。通常は Claude が司令塔、Codex が優先 worker ですが、Claude が利用できない場合は Codex と agy の利用枠を比較して司令塔を切り替えます。

## インストール

```powershell
go install github.com/tik-choco/furu/cmd/furu@latest
# またはソースから
go build -o bin/furu.exe ./cmd/furu
```

`furu.exe` と利用する各 CLI（`claude`、`codex`、`agy`）に PATH を通してください。Codex は `codex login`、agy は `agy` を起動してログインします。Claude Code と Codex の最新版確認には `npm` が必要です。agy の最新版は公式 GitHub Releases で確認します。Linux と macOS では `go build -o bin/furu ./cmd/furu` でビルドできます。

## コマンド

| コマンド | 動作 |
| --- | --- |
| `furu [Claude の引数 ...]` | バージョンとログイン状態を確認し、Git を同期してから Claude を起動します。利用できない場合は Codex / agy を自動選択します。 |
| `furu codex [Codex の引数 ...]` | Claude の利用枠やログイン状態に関係なく、同じ作業ディレクトリで Codex を司令塔として起動します。 |
| `furu agy [agy の引数 ...]` | 同じ作業ディレクトリで agy を司令塔として起動します。初期プロンプトは `-i "依頼"`、非対話実行は `-p "依頼"`。 |
| `furu codex --from-claude <session-id または transcript.jsonl>` | 指定した Claude の会話を公式の移行 API で取り込み、Codex の司令塔として再開します。 |
| `furu --no-update [Claude の引数 ...]` | ログイン状態を確認し、キャッシュ済みのモデル情報を表示し、Git を同期してから Claude を起動します。 |
| `furu --no-pull [Claude の引数 ...]` | Git の fetch、ブランチ切替の確認、fast-forward 更新を省略して Claude を起動します。 |
| `furu doctor` | 3つの CLI のバージョン、最新版、ログイン状態（agy は利用枠取得で確認）、契約プラン・利用枠、使う commit コマンドを表示します。 |
| `furu update` | Claude Code・Codex・agy を、最新版より古い場合にのみ更新します。 |
| `furu config` | 設定ファイルのパスと有効な設定を表示し、設定の JSON に続けて使う commit コマンドと選択元を表示します。 |
| `furu model` | モデル設定を表示し、端末からは対話形式で変更できます。 |
| `furu status [--cached]` | Claude・Codex・agy の利用枠、契約プラン・相対容量、委譲実行実績を表示します。`--cached` は CLI に問い合わせません。 |
| `furu help` | ヘルプを表示します。 |
| `furu mcp` | 司令塔が起動する stdio MCP サーバーです。 |

個人用に作っているツールです。モデルはファミリー指定で最新版に追従します。

`--resume` や `-c` などの引数は Claude に渡ります。`--model` と `--effort` を指定すると、Orchestrator の既定値を上書きできます。

### Claude の利用枠が切れた場合

通常起動時は Claude を優先します。CLI がない、未ログイン、または Orchestrator モデルの利用枠が枯渇している場合、Codex と agy の適用対象の利用枠から、後述のスコア（Codex 優先、agy に15ポイントのペナルティ）で司令塔を選び、理由を表示します。片方が利用できなければ他方を選び、両方が利用できなければエラーにします。どの司令塔でも furu の Orchestrator 用プロンプトと MCP の `delegate` が設定されます。Codex の司令塔と Codex worker、および agy の同じモデルグループの司令塔と worker は利用枠を共有します。引数なし、単一の初期プロンプト、または明示的な `--resume <Claude のセッション UUID>` が対象です（UUID 指定時は公式移行が可能な Codex を優先します）。他の Claude 専用引数は転送しません。

対話セッション中に利用枠が切れると、Claude の [StopFailure hook](https://code.claude.com/docs/en/hooks#stopfailure) で `rate_limit` を検知して対象の会話を記録します。API エラーが発生しない場合も、未完了のユーザープロンプトがあり利用枠の枯渇を確認できれば移行対象にします。Claude を `/exit` などで正常終了すると、Codex が利用可能なら furu が [Codex App Server の公式移行 API](https://learn.chatgpt.com/docs/app-server#detect-and-import-external-agent-config) でその会話だけを移行して再開します。Codex が利用枠切れ・未ログイン・未インストールで agy が利用可能な場合は、agy を起動し、Claude の transcript（`.jsonl`）のパスを初期プロンプトで渡して直前の依頼と進捗を読み取り継続するよう指示します。これは公式移行ではなく、新規会話から履歴を参照する方法です。Claude のプロセスを強制終了せず、履歴が確定した後に引き継ぐため、同じ端末で二つの対話画面が競合しません。

移行済みの同じ履歴は Codex の公式移行記録と内容のハッシュで照合して再利用します。Claude の元の会話や作業ファイルは変更しません。Claude が異常終了した場合は自動移行せず、移行 API が利用できない場合と同様に元のセッション ID を使った再試行方法を表示します。利用枠が回復して Claude で正常にターンを完了した場合は保留中の引き継ぎを取り消します。

手動で会話を引き継ぐ場合は、同じプロジェクトで以下を実行します。

```powershell
furu codex --from-claude <ClaudeのセッションUUID>
```

UUID の代わりに Claude のセッション履歴 `.jsonl` のパスも指定できます。明示的な UUID なしの `-c` などでは別の会話や worker の履歴を誤って取り込まないよう、自動引き継ぎを行いません。履歴を特定せずに司令塔を指定したい場合は以下を実行してください。

```powershell
furu codex
furu agy
```

これらのコマンドは Claude の事前確認と Git の同期を省略します（利用枠の取得は行います）。Codex のモデル設定は Codex の通常設定に従い、furu の MCP 設定は起動時のみ適用されるため、永続的な `config.toml` の変更は不要です。agy はセッション専用の一時ディレクトリに `.agents/plugins/furu/` の MCP 設定、`.agents/agents/furu-orchestrator.md` のプロンプト、利用枠 hook を生成し、`--add-dir` と `--agent furu-orchestrator` で読み込みます。終了時に一時ディレクトリを削除し、永続的な `mcp_config.json` や `settings.json` は変更しません。作業中のファイルはそのまま利用できます。Claude の利用枠が回復したら `furu` で再び Claude を起動できます。

セッションの移行処理は [OpenAI 公式の Claude Code 用 Codex プラグイン](https://github.com/openai/codex-plugin-cc/blob/main/plugins/codex/scripts/lib/codex.mjs) と同じ公式 API を使用します。移行の対象は会話であり、実行中のプロセス、承認状態、外部ツールの接続状態などがそのまま移行されるわけではありません。

## 画像の受け渡し

`delegate` の `images` に画像ファイルのパス（絶対パス、または `cwd` からの相対パス）を渡すと、Codex には `-i` で画像を添付します。Claude と agy には `task` にパスを追記し、画像を開くよう指示します。agy では作業ディレクトリ外の画像の親ディレクトリを `--add-dir` で追加します。

`write=true` で `cwd` の外にある画像を渡すと、Codex と Claude のどちらも `--add-dir` で画像の親ディレクトリを書き込み可能にします。

Claude Code にパスなしで貼り付けた画像はファイルとして残らないため、worker に渡せません。画像をファイルとして保存してパスを伝えるか、ファイルをドラッグ＆ドロップしてパスを渡してください。

## 設定

Windows では `%AppData%\furu\config.json` に設定を置けます。実際のパスは `furu config` で確認できます。ファイルがなければ組み込みの既定値を使い、指定した項目だけを上書きします。worker の既定タイムアウトは 30 分です。

```json
{
  "orchestrator": { "effort": "high" },
  "orchestrator_agy": { "model": "gemini-pro-orchestrator-neon" },
  "allow_premium_models": ["astra"],
  "worker_timeout_minutes": 45,
  "tiers": {
    "normal": { "codex": { "effort": "medium" } }
  }
}
```

`git_sync` は既定で `true` です。起動時に Git の作業ツリーで fetch し、`main` / `master` で `develop` があれば端末で切り替えを確認します。現在のブランチは upstream から fast-forward で更新します。`"git_sync": false` で無効にできます。

### 利用枠に応じた委譲

既定では Claude の利用枠を計画・レビュー・統合に温存するため、調査・実装・テストを小さく分割して Codex / agy worker に優先的に委譲します。worker に渡す入力は必要最小限にします（長い入力は利用枠を早く消費します）。Claude には UserPromptSubmit hook で、agy には PreInvocation hook でキャッシュ済みの利用状況を伝えます。agy の hook はユーザー入力・利用状況が変化したときだけ追加コンテキストを注入します。直接作業の全面禁止は行いません。

起動時・セッションの稼働中と委譲時には、[Claude Code の公式 `/usage` コマンド](https://code.claude.com/docs/en/commands)、[Codex App Server の `account/rateLimits/read`](https://learn.chatgpt.com/docs/app-server)、`agy usage --json` を使用してサブスクリプションの利用枠を取得します。agy の Gemini 枠と Claude/GPT 枠は独立して評価します。通常は2分間キャッシュし、10分以上古いデータや取得できない利用枠は不明として扱います。Claude の [status line](https://code.claude.com/docs/en/statusline#rate-limit-usage) からは公式 JSON データも取得し、最新の値がある場合は重複する CLI 問い合わせを省略します。ただしモデル別の利用枠は独立して更新します。agy の [status line](https://antigravity.google/docs/cli/statusline/) も quota JSON から利用率を更新し、既定の status line に furu の利用状況を追加表示します。API キーからサブスクリプション残量を推定したり、認証トークンを直接読み取ったりしません。

`backend=auto` は以下の規則で worker を選びます。

- 適用対象の利用枠の最大使用率を Pressure とし、残りの相対容量を `(100 - Pressure) × capacity` と見積もります。Codex の score は `100 - 残りの相対容量`、agy はこれに15を加えます。score の小さい方を選び、同点なら Codex にします。プラン不明で capacity=1 の場合は従来の Pressure / Pressure + 15 と同じです。Claude が利用できない場合の司令塔選択にも同じ式を使います。
- Codex / agy の利用可能な全候補が90%以上使用済みで、Claude が60%以下かつ各候補より残りの相対容量が25以上多い場合は Claude worker を利用します。大容量の Claude でも60%の温存条件自体は維持し、司令塔用の枠を残します。
- 利用枠が不明なら通常は Codex 優先ですが、Codex が既知の85%以上で agy が利用可能（使用率不明）の場合は agy を選びます。
- 利用枠が100%に達した候補や利用不可の候補を除外します。Codex と agy が共に利用不可なら Claude、全候補が利用不可ならエラーを返します。選択した worker が見つからない、または起動前に失敗した場合は残りの利用可能な候補を選び直します。

明示的な backend 指定（`codex` / `claude` / `agy`）では自動切替を行いません。worker の起動後に失敗したタスクは別バックエンドで自動再実行しません。ただし CLI の構造化された応答からモデル選択の拒否で作業が始まっていないことを確認できた場合に限り、同じバックエンドの下位モデルで1回だけ再試行します。モデル・ツールの処理が始まった可能性がある場合、利用上限・通信エラー・タイムアウトや判定できない場合は再試行しません。差し替え理由は worker の結果ヘッダに表示します。

Codex の worker が失敗した場合は、Codex が JSON 出力で報告した最後のエラーを `codex error:` として stderr より前に表示します。安全判定による拒否と分かる場合は、承認や設定の問題ではなく、同じ依頼の再送では解決しないことも併記します。

`furu status` で3つの CLI の利用枠、リセット時刻、委譲試行・失敗・フォールバックの累計を確認できます。利用率のキャッシュと委譲メタデータ（時刻、モデル、難易度、所要時間、結果、選択理由）は設定ディレクトリ内の `usage/` に保存します。利用率のキャッシュは `CODEX_HOME` / `CLAUDE_CONFIG_DIR`、agy はホームディレクトリと認証用環境変数のハッシュでプロファイルごとに分離します。タスク本文・画像・認証情報は記録しません。

```json
{
  "adaptive_delegation": true,
  "usage_statusline": true
}
```

`adaptive_delegation: false` で動的な利用枠取得・ルーティング・計測・Hook（利用上限時の自動引き継ぎを含む）を無効化できます。`usage_statusline: false` で既存のカスタム status line を維持できます（furu の定期取得とルーティングは継続します）。furu が設定する status line は起動した Claude / agy セッション内のみ適用されます。

### 契約プランに応じた最適化

Claude は `claude auth status` の `subscriptionType` / `planTier`、Codex は App Server の `account/rateLimits/read` の `planType`（なければ `account/read`）からプランを取得します。agy 1.5.25 の `agy usage --json` は利用枠のみを返し、ティアを公開していないため不明扱いにします。認証ファイル・トークンは直接読み取らず、取得したプラン名のみを利用枠キャッシュに保存します。プランが不明・古い場合は容量1、モデル設定は通常の既定値になります。

```json
{
  "plans": { "claude": "max20", "codex": "pro", "agy": "ultra" },
  "capacity": { "codex": 2 }
}
```

`plans` の指定は自動検出より優先し、`capacity` にはバックエンドごとに正の相対容量を指定できます。`furu status` / `furu doctor` にプラン、取得元または設定元、相対容量を表示します。プランの既定の容量は各社の公開情報をもとにした目安です（異なるベンダー、5時間枠と週次枠、モデル間で厳密に比較できる値ではありません）。

| backend | プラン | capacity |
| --- | --- | ---: |
| Claude | `free` / `pro` | 0.2 / 1 |
| Claude | `max`（詳細不明） / `max5` / `max20` | 5 / 5 / 20 |
| Claude | `team` / `teampremium` / `enterprise` / `ultra` | 1.5 / 5 / 1 / 10 |
| Codex | `free` / `go` / `plus` | 0.25 / 0.25 / 1 |
| Codex | `prolite`（`pro100`、`pro5x`） / `pro`（詳細不明） / `pro200`（`pro20x`） / `pro500` | 5 / 5 / 20 / 20 |
| Codex | `business` / `businesspremium` / `enterprise` / `edu` | 1 / 5 / 1 / 1 |
| agy | `free` / `plus` / `trial` / `pro` | 0.25 / 0.25 / 0.25 / 1 |
| agy | `ultra`（詳細不明） / `ultra5` / `ultra20` / `enterprise` | 5 / 5 / 20 / 1 |

[Claude Max](https://support.claude.com/en/articles/11049741-what-is-the-max-plan) の Pro 比5倍・従来の Max 20x、および [Ultra](https://support.claude.com/en/articles/17728952-what-is-the-ultra-plan) の週次10倍、[Claude Team](https://claude.com/resources/articles/claude-team-updates) の Standard より大きい枠と Premium の Standard 比5倍、[ChatGPT Pro](https://help.openai.com/en/articles/9793128-about-chatgpt-pro-tiers) の従来の Plus 比5倍・20倍と追加増枠、[Antigravity のプラン倍率](https://antigravity.google/blog/changes-to-antigravity-plans) の Pro 比5倍・20倍を参考にしています。具体的な倍率が一定でないプランには保守的な推定値を採用します。agy の Claude/GPT 枠は Gemini 枠と別で、倍率も公開されていないため capacity=1（明示的な `capacity` 指定があればその値）とします。実際の使用感に合わせて上書きしてください。

小容量プランでは `simple` 以外の既定モデル・effort を以下のように調整します。JSON でモデルまたは effort を明示した項目は、既定値と同じ値を指定した場合も個別に保持します。`furu model reset` で明示設定を取り除くと自動調整の対象に戻ります。既存の premium モデル制限とカタログ確認は引き続き適用します。

- Claude Free / Pro: `hard` / `very_hard` の Opus を Sonnet に変更し、effort を1段下げます（`normal` と Orchestrator も effort を1段下げます。Orchestrator は計画・レビューの品質を保つため Opus を維持します）。直接作業は特に抑えるようガイダンスに反映します。
- Codex Free / Go / Plus: `normal` の effort を medium、`hard` / `very_hard` を high にします。Codex Orchestrator は引き続き Codex の通常設定に従います。
- agy Free / AI Plus / 通常の AI Pro trial: Neon を Hydrogen に変更し、effort を1段下げます。Orchestrator は Hydrogen medium に変更します。
- `simple` はプランによらず Codex が `terra medium`、Claude が `haiku max`、agy が `gemini-hydrogen low` です。Codex カタログに Terra がなければ Sol を利用します。

### agy worker

調査のみ（`write=false`）は `--mode plan --sandbox`、書き込みあり（`write=true`）は `--mode accept-edits --sandbox` とセッション内の `toolPermission: proceed-in-sandbox` で実行します。既存の権限ルールに従い、永続設定は変更しません。

agy のサンドボックスを使えない環境では、コマンドの実行がすべて拒否されます。Ubuntu では AppArmor が非特権ユーザー名前空間を制限しているときに起こります（`kernel.apparmor_restrict_unprivileged_userns = 1`）。使うには、agy に `userns` を許可する AppArmor プロファイルを追加してください。

拒否されて回答がなく、agy のログでサンドボックスを使えないと確認できたとき、furu は次のように動きます。

- `backend=auto` で、Git の作業ツリーが開始前から変わっていなければ、別の worker でやり直します。変更がある場合、Git の外、作業ディレクトリ外の画像を渡した場合は、二重の作業を避けるためやり直しません。Git が無視するファイルの変更は確認しません。
- その後 1 時間は、同じ `write` の値の `backend=auto` で agy を選びません。`backend=agy` の指定では、そのまま実行します。

| tier | agy の既定モデル | effort |
| --- | --- | --- |
| simple | gemini-hydrogen | low |
| normal | gemini-neon | high |
| hard | gemini-neon | xhigh |
| very_hard | gemini-neon | xhigh |

契約によって Gemini Carbon が利用できないため、既定では Neon を使用します。`agy models` のカタログ（キャッシュを含む）でモデルは利用可能だが effort が見つからない場合は、同じモデルの最も近い effort に差し替えます。モデルが見つからない場合、worker は `gemini-neon`、Orchestrator は `gemini-pro-orchestrator-neon` を優先し、Neon も利用できなければ Hydrogen に差し替えます。いずれもカタログにない場合は起動しません。カタログを取得できずキャッシュもない場合は設定をそのまま渡します。明示的に設定した Carbon が利用可能ならそのまま使用します。

### commit コマンド

`commit_command` の既定は自動検知です。未設定、`""`、または `"auto"` のときは PATH 上の `guru` を探します。`guru save --help` の出力に `--no-push` と `--yes` の両方があれば `guru s -y` を使い、それ以外は通常の git を使います。

`"git"` を指定すると自動検知を無効にして通常の git を使います。それ以外のコマンドを明示すると、そのコマンドが自動検知より優先されます。

ラッパーを使う場合、Orchestrator は `<コマンド> "<メッセージ>"` で commit / push を実行します。Claude Code の `permissions.deny` に `Bash(git commit:*)` と `Bash(git push:*)` を追加し、直接実行を禁止します。自動検知した `guru` では、commit のみなら `--no-push`、ステージ済みの変更だけなら `-s` を付けます。commit の author はその PC の git user のままにし、Claude の署名行（Co-Authored-By）は付けません。

```json
{
  "commit_command": "my-commit-wrapper -y"
}
```

## モデル設定

既定では Codex の `terra`（simple）/ `sol`、Claude の `opus` / `sonnet` / `haiku`、agy の Gemini ファミリーを使い、各ファミリーの最新モデルに追従します。通常起動時に Codex のカタログを更新し、`furu model` や agy の起動時には agy のモデル一覧も取得します。取得に失敗した場合は前回のキャッシュを使います。固定したい場合はモデル ID を指定します。カタログが取得できている場合は、存在しないモデル ID をそのまま起動せず利用可能な候補へ差し替えるかエラーにします。agy の Orchestrator 既定値は Orchestrator (Neon)（`gemini-pro-orchestrator-neon`、effort 指定なし）です。

`allow_premium_models` を省略するか `false` または `[]` にすると、プレミアムモデルの使用を許可しません。`true` は両方を許可します。`["astra"]`、`["fable"]`、`["astra", "fable"]` のように、許可するファミリーだけを指定できます。ファミリー名の大文字・小文字は区別しません。使用するモデルは `tiers` や `orchestrator` で指定します。

Codex の Astra（ID に `astra` を含むモデル）と Claude の Fable（ID に `fable` を含むモデル）は、許可されていなければ worker 起動時にそれぞれ `sol` / `opus` に差し替えます（effort は維持）。Claude の Orchestrator 設定も同様で、起動引数の `--model` で指定したモデルはそのまま渡します。Codex Orchestrator は Codex の通常設定に従います。`furu model` / `furu config` で差し替え対象を確認でき、worker の結果ヘッダにも理由を表示します。`very_hard` の Codex 既定値は `sol xhigh` です。

```powershell
furu model
furu model list
furu model set hard codex gpt-6.3-sol
furu model set vh codex astra xhigh
furu model set o claude opus max
furu model set o ag gemini-pro-orchestrator-neon
furu model set n ag gemini-neon high
furu model set n codex --effort high
furu model reset hard
furu model reset o ag
furu model reset
```

`set` で effort を省略すると現在値を維持します（agy の effort 付きモデル ID はその effort が優先されます）。agy の Orchestrator バリアントには effort を付けません。`reset` は指定した対象のモデル設定を既定値に戻し、対象を省略すると全対象を戻します。バックエンドも指定すると、その設定だけを既定値に戻します。対象の略称は `o`、`s`、`n`、`h`、`vh`、バックエンドの略称は `cx`（Codex）、`cl`（Claude）、`ag`（agy）です。Orchestrator には Claude と agy のモデルを指定できます。

## ライセンス

[MPL-2.0](LICENSE)
