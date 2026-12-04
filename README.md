# issue-desk-worker

各実行PCで動くWorkerのGo実装です。受付のServer・ブラウザ画面・DB操作は含みません。

## 構成

- `cmd/worker`: 起動と設定の確認。
- `cmd/hostd`: ホスト上でのWorker更新と実地確認。
- `cmd/review-counts`: 完了結果からレビュー件数を集計。
- `cmd/desk`: 指定した受付APIの診断・読取・操作。
- `internal/config`: 3項目の設定、HTTPS接続先、PC別トークンファイルの検査。
- `internal/intake`: 設定取得、heartbeat、仕事取得、lease更新、状態報告のHTTP API。
- `internal/execution`: AI実装・固定テスト・独立レビュー・公開・マージと依頼キュー。
- `internal/journal`: 工程と送信結果の永続化。
- `internal/webhook`: 認証済みWebhookの起動合図。
- `internal/runtime`: 仕事の生存期間、lease喪失時の中断、公開前の所有確認、終了処理。

## 設定

```json
{
  "serverUrl": "https://issue-desk.example",
  "serverTokenFile": "private/intake-token",
  "workerId": "worker-01"
}
```

`serverUrl`は認証情報・パス・クエリ・フラグメントを含まないHTTPS URLです。`workerId`には受付に登録された、英数字で始まる英数字・`_`・`.`・`-`の1〜64文字の担当名を指定します。設定ファイルは上記の3項目だけを受け付けます。トークンファイルの相対パスは設定ファイルの場所を基準に解決し、所有者以外が読めるファイルは拒否します。資格情報をGitへ追加しないでください。

## ビルドと確認

```sh
make check
make build REVISION="$(git rev-parse HEAD)"
./bin/worker version
./bin/worker check --config /絶対パス/config.local.json
```

`REVISION` の既定値は `development` です。固定検証は `sh scripts/verify.sh` です。gofmt（作業ツリー直下の `.tmp/` は対象外）・deadcode・staticcheck・`go vet ./...` の後、引数が無ければ `internal/execution` をテスト名で `VERIFY_EXECUTION_SHARDS`（未設定または空文字の場合は4）組に分けて別プロセスで同時に流し、ほかのパッケージも同時に流します（各パッケージの期限12分）。組数には実行シェルで扱える正の整数（1以上）を指定します。有効な組数は指定値とテスト名の件数+1の小さい方です。指定値が件数を超える場合はテスト名の列挙順に出力し、空の組は実行しません。無効な値を指定すると、テスト名を取得する前に検証がエラー終了します。引数があるときは `go test -timeout=12m <引数> ./...` を1回流し、組には分けません。`make check` は `VERIFY_TEST_FLAGS=-race sh scripts/verify.sh` で、組に分けたまま各 `go test` に `-race` を付けます（`-race` はcgoとCコンパイラーを要します）。`internal/execution` を1プロセスで `-race` 付きで流すと、期限12分を超えるためです。

接続設定と同じディレクトリの `providers.json` に `codex`・`claude`・`antigravity` から重複なく1〜3件のJSON配列を保存すると、`check` と `run` は選択したCLIの版と認証を検査します。ファイルがない場合は従来のCodexと設定済みClaudeを検査します。不正なファイルや選択したCLIが未登録の場合は起動しません。`worker version --capabilities` は対応する保存形式の版をJSONで返します。

`check`は受付の設定APIを読み、PC別設定を取り出したうえで、Gitea監視アカウントとその権限、実行状態フォルダー、選択したCLIの認証、実際のsandboxによる資格情報・状態の隔離を検査します。heartbeatや仕事の取得は行わず、journalロックも取りません。全検査に合格すると設定の版と`executionReady: true`を表示し、トークンは表示しません。

## 常駐処理

```sh
./bin/worker run --config /絶対パス/config.local.json
```

受付から設定を読み、選択したCLIの認証・版と、Codex CLIを用いた資格情報と状態領域の隔離を検査してから仕事を取得します。AI実装、固定テスト、独立レビュー、PR公開、マージの番、fast-forwardマージ、使用量と結果報告を管理します。受付が2回の独立レビューを配布した構成では、実装担当以外の2つの実行先で、それぞれ1回行います。旧受付からの構成は従来どおり1回の独立レビューを行います。無効または未設定の担当があれば、実装担当が有効なときはその実行先を使い、その他の場合は利用できる担当を使います。同じ実行先で2回行うときも、実装および互いのレビューとセッションを共有しません。停止・追加指示を受付APIから受け取り、実行中の子プロセスを中断します。

受付が配った仕事のleaseを更新し、公開前に所有権とマージの番を照合します。手動マージとブランチ指定のPR作成は、実装枠が埋まっていても処理できます。

差分がない依頼は、受入条件ごとの対象版の根拠が揃うまで完了しません。この判定により依頼が止まり続ける場合は、`internal/execution/no_diff_evidence.go` の空差分完了の照合と、その通常・再開経路への適用を直接PRで元に戻せます。

- [取得の再試行・公開条件・依頼キュー](docs/worker-runtime.md)
- [生存・負荷・受け取り保留](docs/heartbeat.md)と[leaseの診断](docs/lease-diagnostics.md)
- [継続時に作業ツリーを確認できない場合](docs/continuation-cause-315.md)
- [レビュー件数の集計](docs/review-counts.md)

## 実行エラーの受付向け分類

受付の `view.lastExecutionError` とWorkerログを突き合わせるには、[分類値・HTTPステータスの対応](docs/worker-runtime.md#実行エラーの受付向け分類)を参照してください。

## desk CLI

Workerと同じ3項目の設定を使います。

```sh
./bin/desk doctor --config /絶対パス/config.local.json
./bin/desk get --config /絶対パス/config.local.json --path '/api/v1/client-config?host=実行PCの担当名'
./bin/desk operation --config /絶対パス/config.local.json --method POST --path /api/issues --body-file /絶対パス/request.json
```

接続先の制約、標準入力と本文ファイル、送信IDと再送、応答形式・秘匿、終了コードは[desk CLI](docs/desk-cli.md)を参照してください。

## hostd

`cmd/hostd`はホスト上で1周期を実行します。Workerの3項目設定とは別に、既存のhostd設定・専用の`idh_`トークン・registryの読取専用パスワードを使います。

```sh
CGO_ENABLED=0 go build -trimpath -o bin/hostd ./cmd/hostd
./bin/hostd --config /絶対パス/hostd/config.json --check
./bin/hostd --config /絶対パス/hostd/config.json
```

登録済みのWorker版を各PCへ即時反映するには `hostd update-now --config /絶対パス/hostd/config.json --wait 10m` を使います。登録と各PCの切替は別です。`--check`・実行ロック・終了コード・待機と復旧は[hostd更新手順](docs/hostd-update.md)、設定・Linux/macOSの導入・install指示の停止条件・実地確認は[hostdの設定・導入・実地確認](docs/hostd-setup.md)を参照してください。通常の5分周期は変更しません。

## Workerイメージ

`Dockerfile`は既存の固定AIツールイメージを`TOOLS_IMAGE`で指定して作ります。最終イメージへコピーするのはAIツール、Goツールチェーン、Worker/desk/hostdバイナリ、起動スクリプト、Workerの局所導入・受付窓口・認証用の配布資産です。Server・Client・DBコードは含みません。

```sh
docker build --build-arg TOOLS_IMAGE=固定されたツールイメージ --build-arg ISSUE_DESK_REVISION=40桁のコミット -t 配布先/issue-desk-client:タグ .
```

Pythonが必要な実行先は`--target client-python`を指定します。`deploy/compose.yaml`と`deploy/update-linux.sh`は既存のregistryタグ、サービス名、volumeを使います。WebhookはWorkerが直接受け、更新スクリプトは旧Webhook入口コンテナを停止してからWorkerを起動します。資格情報と状態volumeを保持して更新し、volumeは削除しないでください。旧greenと共有volumeは自動削除しません。

hostdはイメージだけを更新し、配置済みのcomposeや更新スクリプトは置き換えません。そのため旧composeの入口に向けて、互換用の`worker webhook-proxy`がWorkerへ転送します。新しい配布資産へ切り替える前に、greenが稼働していないこととWorkerのWebhook待受がコンテナ外から到達できることを確認してください。更新スクリプトは旧hostd向けの互換引数も受け付けます。

## 局所導入と診断

起動時は受付の設定、Gitea監視アカウントと権限、実行状態の保存、CLIの版と契約認証、資格情報・状態の実隔離、保存済みの仕事の復旧、Webhook待受を確認します。`worker check` の内容は「ビルドと確認」を参照してください。起動不成立時はheartbeatに `ready=false` と失敗項目を送り、仕事を取得しません。

### 監視WorkerのCodex再ログイン

[Codex再ログイン手順](docs/codex-login.md)で対象Workerの認証保存先を確認し、同じ保存先でログインと起動検査を行います。Claudeの利用上限時に使うキーの設定は[Claude APIキーの配置と更新](docs/api-key.md)を参照してください。

### トークンとホストの導入

`worker token-place --config /state/config.local.json --phase existing|check|write|verify --kind worker-token --worker-id 担当名`は標準入力の既存GiteaトークンをworkerAccountsの所有者と照合します。writeではstate/private/worker-tokenへ0600で原子的に置換します。トークンを発行・失効しません。両色へ置く場合は両方をcheckした後でwrite・verifyします。

hostdのLinux導入（`deploy/client/linux-hostd/install.sh`とsystemd user unit）は[hostdの設定・導入・実地確認](docs/hostd-setup.md#linuxの導入installsh)を参照してください。

チャット窓口の配布はIntakeのdeploy/clientsが管理します。`deploy/client/login-antigravity.sh`は同じcomposeの認証volumeに対して、保護設定をGo入口で準備してからログインします。WorkerはAntigravityの実装・独立レビューの呼び出し前にも保護設定を準備します。Linuxの更新はホストのPython 3を使い、Node.jsはWorkerイメージ内の固定版を使います。

## 固定テスト

[テスト環境](docs/test-environment.md)に一時領域・依存の取得・ブラウザ試験の実行条件を、[実行証拠と検証診断](docs/execution-evidence.md)に結果と再実行の扱いを記載しています。

## 独立した固定ツールの構築

ツールイメージの作成・版の検証・Workerへの受け渡しは[固定ツールの構築](docs/test-environment.md#独立した固定ツールの構築)を参照してください。

## 作業ツリーへの反映・通知・追加指示

controllerのdeleteFilesとClaudeの`.claude-staged`は一覧全体を検証してから適用し、リンク・作業ツリー外・Gitメタデータ・worktrees・競合解消の許容範囲外を拒否します。親dirfdを固定して経路差替でも作業ツリー外へ作用せず、反映履歴をjournalへ保存します。stageはcompleted後だけ反映し、コミットしません。

Issue・PRへの投稿（outbox、承認時の後続案、再投稿コマンド）の扱いは [Issue・PRへの投稿](docs/issue-comments.md) に記載しています。

画面/APIの追加指示はcommand ID付きで保存し、text/contextを次の実装とレビューへ渡します。停止を優先しても指示は保持し、Serverの新Descriptorに同じIDがあれば二重に積みません。取得済みleaseがExecuteに登録される前の指示をstaleとして消費しません。poll周期はassignments.pollSeconds（未指定300秒）です。認証済みWebhookはschedulerを起こします。

## 報告と使用量

[実装報告と使用量](docs/execution-evidence.md#実装報告と使用量)に、報告の補完、回数上限、中断時の使用量、範囲縮小の扱いを記載しています。

## Appleネイティブ検証

Repositoryのoptional `nativeTestHost`を設定すると、Issueと手動PRのマージ前に公開済みhead・現在のbase・マージ予定treeを固定した`native_test`を配布します。固定IDで結果を確認し、`passed`と全SHAの一致を必須にします。失敗・未実行・期限切れ・設定変更・lease/merge turn喪失時はマージを保留します。保留した仕事は実装の修復再試行へ戻しません。未設定のリポジトリではネイティブ検証を要求しません。

`assignments.hostRoles[host]`（無ければ設定トップの`hostRole`）は既定`implementation`または`test-only`です。後者は`repositories`を空にし、実装・PR保守を取得できません。`testRepositories`で許可した対象だけを独立した`worker apple run --config PATH` / `worker apple check --config PATH`が検証します。設定はWorkerと同じ `serverUrl`・`serverTokenFile`・`workerId` の3項目です。Macの別ID登録・Docker DesktopとLaunchAgentの準備は[Appleホストの導入手順](deploy/client/macos-apple/README.md)を参照してください。
