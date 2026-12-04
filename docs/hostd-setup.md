# hostdの設定・導入・実地確認

`cmd/hostd`はホスト上で1周期を実行します。Workerの3項目設定とは別に、既存のhostd設定・専用の`idh_`トークン・registryの読取専用パスワードを使います。トークンとパスワードは設定ファイルと同じフォルダーの`token`と`registry-password`に0600で置きます。登録済みのWorker版を即時反映する手順、`--check`、実行ロック、終了コードは[hostd更新手順](hostd-update.md)に記載しています。

## 設定と周期実行

```sh
CGO_ENABLED=0 go build -trimpath -o bin/hostd ./cmd/hostd
./bin/hostd --config /絶対パス/hostd/config.json --check
./bin/hostd --config /絶対パス/hostd/config.json
```

通常は既存のホストタイマーから5分ごとに呼びます。設定の`url`はHTTPS、`host`は自分の担当名、`clientDir`は`compose.yaml`・`.env`・`update-linux.sh`を置く絶対パスです。

更新は新しい引取の停止と新鮮なidle heartbeatを確認し、指定されたタグ・digestの起動を確認します。失敗時は前の環境へ戻します。工程と結果を原子的に保存し、結果送信の再試行で更新を繰り返しません。Dockerの環境失敗は版の不具合と区別して報告します。

アプリの配置はローカル`apps`一覧の`repo/path/workDir/composeFiles/envFile/before/after/health`だけを使います。checkout後にsymlinkと実パスを検証し直し、起動確認に失敗した配置を前のコミットへ戻します。`readers`の`repo/path/checkCommand`はcleanな既定枝だけをfast-forwardします。`liveChecks`の`repo/path/command/timeoutSeconds`と遠隔依頼が完全一致した場合だけ実地確認を実行し、16KB以内の数値指標と検査結果だけを報告します。任意の遠隔コマンドは実行しません。

## Linux hostdのinstall指示

受付が配る`install`指示と、各PCで手動実行する`update-now`は停止条件が異なります。`update-now`はdrainを維持したまま公開中の仕事の完了を待ち、`--wait`の待機期限では切り替えず、drainと待機状態を保持して終了します。drainは、更新結果の報告後や、待機中に配信対象がなくなった場合などにも解除されます。drain自体の期限到達時、またはdrain中に新しい実装を検出した時は、切り替えずに解除します（[hostd更新手順](hostd-update.md)）。`install`は次のとおり、公開中の仕事を待ちません。

- 先に版を取得し、引き取り停止（drain）の応答と新鮮なheartbeatを確認します。確認できなければ停止しません。
- 確認後は、公開中の仕事が残っていてもWorkerをSIGTERM・猶予60秒で停止します。
- コンテナの停止を確認してから指定版へ切り替え、稼働コンテナのdigestと新版のready heartbeatを確認します。
- 失敗時は直前の環境へ戻し、環境変更前の失敗でも停止した旧Workerを起動し直します。
- リースを返すAPIは呼ばず、保存済み工程・結果・未送信使用量の照合と再開は期限切れ後の再配布に委ねます。
- 指示と未送信結果はhostdの状態領域へ原子的に保存し、同じIDを二度実行せず同じ結果を再送します。
- `rollback`・`pin`・`follow`指示は`unsupported`です。installによる版の固定は行わず、次の通常更新では受付のdesiredへ追従します。

## Linuxの導入（install.sh）

`deploy/client/linux-hostd/install.sh`は配置先・担当名・HTTPS受付URL・Workerイメージ・任意のhostd配置先を引数で受け、既存hostdトークンとregistryパスワードの2行を標準入力で受け取ります。新バイナリ・設定の検査を済ませ、既存の制限・apps/readers/liveChecksを保ったまま5分周期のcrontabへ置きます。NAS側の資格情報発行、OS導入、全PCへの導入順序はIntakeの導入処理が管理します。

NASのようにcrontabの更新が許されない既存systemdホストでは、権限を変更せず`deploy/client/linux-hostd/issue-desk-worker-hostd.service`と同名の`.timer`をuser unitとして使います。標準配置は`~/.local/share/issue-desk/worker/hostd/hostd`と同じフォルダーの`config.json`・既存`token`・`registry-password`です。Worker imageから抽出したバイナリを`--check`してから、2つのunitを`~/.config/systemd/user/`へ配置し、`daemon-reload`後にserviceを1回実行します。`systemctl --user show issue-desk-worker-hostd.service -p Result -p ExecMainStatus`と受付のhostdHealthで実周期の成功を確認してからtimerを有効化します。timerは完了後5分周期です。既存のcron周期がある場合は同時起動せず、そのhostd行だけを保留します。

unitはそのプロセスだけ`env -u GODEBUG`で起動します。cron installerでcrontab更新が拒否された場合は非0で終了し、`linux_hostd_installed`を出しません。バイナリと資格情報の配置だけを周期登録成功と扱わず、systemdの実周期とtimerの次回時刻まで確認してください。

## NASホストの実地確認

`hostd live-check --config <live-check-host.jsonの絶対パス>`で実行します。単独設定の各`liveChecks`項目に`"checkout": true`を指定すると、cleanな専用Git作業ツリーで`origin`の既定ブランチを取得し、そこから到達できる依頼コミットをdetachedで取り出してから実行します。追跡対象外ファイルを含む未コミット変更がないこと、`origin`が対象リポジトリを指し、PC側のGit認証で取得できることが必要です。取得・到達確認・取り出しに失敗すると`checkout_failed`を返します。未指定ではHEADが依頼コミットと一致する必要があります。url/host/tokenFile/stateFile/liveChecksと保存済み{id,result}、0600の本人Bearerを使い、registry-passwordを要求しません。NASの既存Codex bindはCODEX_AUTH_DIR、Webhook公開先はWEBHOOK_BIND/WEBHOOK_PORTで.envに指定できます。未指定ならCodex認証はvolume、Webhookはloopback公開です。

## macOSの単独実地確認

Apple SiliconのmacOSで、別途用意した実行可能なMach-O arm64版hostd、Python 3、Gitと、受付へのHTTPS接続を使います。作業ツリーのoriginとGit認証を事前に用意し、既存の受付側経路で発行したトークンを標準入力に1行入力します。管理者権限やDockerは不要です。

```sh
bash deploy/client/macos-live-check/install.sh /絶対パス/hostd PC名 https://受付URL owner/repo /絶対パス/作業ツリー 300 true コマンド 引数
```

最後の引数以降はコマンド配列です。`true`はcheckoutを有効にし、`false`は無効にします。空白を含む引数はシェルで引用してください。LaunchAgentは対話シェルのPATHを引き継がないため、コマンドには実行ファイルの絶対パスを指定し、コマンド内で呼び出すツールも絶対パスを使うか、コマンド内でPATHを設定してください。実地確認ではcheckoutの設定にかかわらずGitを呼び出すため、LaunchAgentのPATHからGitを実行できる必要があります。設定・トークン・状態は `~/Library/Application Support/issue-desk/live-check` に保存され、利用者のLaunchAgentが5分ごとに実行します。標準出力と標準エラーは `/dev/null` に破棄されます。登録状態は `launchctl print gui/$(id -u)/com.issue-desk.live-check` で確認できます。停止するには `launchctl bootout gui/$(id -u)/com.issue-desk.live-check` を実行します。

iOS simulatorを使う確認はMac上で実行し、作業ツリーとコマンドを実地確認用に設定してください。
