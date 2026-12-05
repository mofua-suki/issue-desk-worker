# desk CLI

`cmd/desk`は、設定済みの受付APIを診断・読取・操作する入口です。基本コマンドは[README.md](../README.md)にあります。

## 設定

Workerと同じ3項目の設定（`serverUrl`・`serverTokenFile`・`workerId`）を使います。

```sh
./bin/desk doctor --config /絶対パス/config.local.json
./bin/desk get --config /絶対パス/config.local.json --path '/api/v1/client-config?host=実行PCの担当名'
./bin/desk operation --config /絶対パス/config.local.json --method POST --path /api/issues --body-file /絶対パス/request.json
```

`doctor`は設定APIを読み取るだけで、heartbeatや仕事取得を行いません。`get`は明示したAPIを1回読み取ります。`operation`はPOST・PUT・PATCH・DELETEとAPIパスを明示したときだけ送信します。

## 認証と接続先

接続先は設定済みServerの`/api/`配下に限ります。任意URL、画面のCookie、一時キー、独自の認証ヘッダーへの切り替えはできません。操作可否はServerが判断し、拒否された操作の別経路での再送は行いません。

## 標準入力と本文ファイル

`--body-file`で本文のJSONファイルを指定します。`--body-file -`なら標準入力からJSONを読み取ります。引数に本文やトークンを直接渡す機能はありません。

## 送信IDと再送

送信ID（`id`・`requestId`など）は対象APIの契約に従って本文に指定します。本文のbytesとIDはそのまま送信し、IDの生成・置換・自動再送をしません。応答が届かなかった操作は、同じ送信IDの受付結果を読取APIで照合してから扱います。

## 応答形式と秘匿

`doctor`が成功すると、`status`と`body`はなく、診断結果として`workerId`・`configVersion`・`configurationVersion`を持つJSONを返します。`get`・`operation`と、`doctor`がHTTPで拒否されたときの応答は`status`と`body`を分けたJSONです。`bodyType`は`json`・`text`・`empty`、読取不能なら`unavailable`です。トークン・秘密に該当する応答値は伏せ、`redacted: true`を付けます。JSONの数値を浮動小数点に変換しません。HTTP転送も元のstatusを表示し、転送先へ追従しません。

## 終了コード

HTTP 2xxが0、HTTPによる拒否・失敗・転送が1、ローカル設定・引数・通信の失敗が2です。応答を得たHTTPエラーと、応答を得られない通信失敗を区別します。
