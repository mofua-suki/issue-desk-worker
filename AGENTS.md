# 作業するエージェントへ

- Workerの実装・検証はNAS以外の実行PCで行う。
- 受付APIの実装、ブラウザ画面、ServerのDB操作を含めない。API契約に従って通信する。
- Worker・deskの設定はserverUrl・serverTokenFile・workerIdの3項目（[README](README.md#設定)）。hostdはこれとは別の専用設定・`idh_`トークンを使う（[hostdの設定・導入・実地確認](docs/hostd-setup.md)）。秘密・runtime・ローカル設定をGitへ追加しない。
- 仕事の取得は再送しない。lease・epochを照合し、喪失時は実行・公開を中断する。
- 認証と資格情報・状態の隔離を検査してから仕事を取得する。既存Workerの手動入替は `hostd update-now --wait` で引き取り停止と実行・送信（公開中を含む）の完了を待つ。受付のLinux `install` 指示は公開中の仕事を待たずに停止するため手動入替に使わない。手順・終了コードは[hostd更新手順](docs/hostd-update.md)。
- 専用ブランチとPRを使う。検証は固定検証と同じ `sh scripts/verify.sh`（gofmt・テスト品質Lint・AI使用量Lint・deadcode・staticcheck・go vet・go test。`internal/execution` は組に分けて同時に流す）で行う。`internal/execution` を `go test` の既定の期限（10分）でまとめて流すと時間切れになる。
- 入力と条件を静的に判定できる禁止事項は、既存Lintまたは同じ固定検証のLintで先に検査する。製品の応答・永続化・権限・再試行など、実行して得られる利用者に影響する挙動はテストで確認する。文言照合だけ（D1）、コードの書き方だけ（D2）、同じ経路・入力の重複（D3）、製品の挙動を通らないもの（D4）、実質検証がない・環境変数を条件にskip/returnして通常の検証で走らない・条件なしにskipされる（D5、計測に限らない）、削除済み機能・一回限りの移行・旧実装との一致だけ（D6）は追加しない。prevention.kind=testも挙動を検証し、資料・プロンプトの文言照合は再発防止に数えない。レビューでは差分で追加・変更されたD1〜D6のテストに削除を求める「実施する」の指摘を行い、重大判定は変えない。
- 資料（README・docs）には今の仕様・契約・運用手順と、後の変更で要る制約・理由だけを書く。変更範囲の理由・導入順・検証結果・移植しなかった経緯・旧版との違いなどPRでしか意味のない内容はPR本文に書く。古くなった記述は書き足さず該当箇所を書き換える。内部手順・定数・版は複製せず、正本の資料・コードへリンクする。暫定互換を置くときは終了条件（何が完了したら削除するか）を記録し、導入元の完了を確認できた場合だけ削除する。確認できなければ残して理由をPR本文に書く。
- 固定検証のテスト品質Lint（`go run ./cmd/check-test-quality`、リポジトリ直下で実行）はGoのテストファイルで次の目印を検出して失敗する: 製品の.go・.md・.yaml・.yml・.json・.mts・README・openapi・Dockerfile・シェルスクリプトをテストに書いた固定のパスで読んで照合する（testdata・fixtures、実行時に作った場所のファイルは除く）、go/parser・go/ast・go/formatのimport、環境変数を条件にskipするテスト、テスト本体とt.Runの直下で環境変数を条件に（ログだけ出して）returnするテスト（else if・switchを含む。os.Exitを呼ぶヘルパープロセスと、returnの前に別の処理をする分岐は除く）、条件なしのskip（t.Run内を含む）、旧実装（legacy*）との比較。ツールやDockerが無いときのskipは対象外。Go以外のテスト（`*.test.sh`・`*.test.mjs`・`*.test.mts`）はGoのテスト（exec.Command・exec.CommandContext・process.Runの引数）かDockerfileのRUNから実行し、コメント・COPYでしか名指しされないものも同じ検証で失敗する。目印は品質の確定判定ではない。検出されたら挙動を検証するテストへ直すか、必要性を確かめて `internal/testlint/allow.txt` に `ファイル|テスト名|目印` と理由をタブ区切りで1行足す。importはファイル単位で、テスト名を特定できない。検出されなくなった許可項目は削除する。
