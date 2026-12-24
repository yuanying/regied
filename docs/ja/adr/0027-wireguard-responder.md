# ADR 0027: 端末から張る WireGuard を終端し、返事の回線を選ぶ

- Date: 2026-12-24
- Status: Accepted

## 背景

2 回線の構成では IPv4 の既定経路が DS-Lite でも、外から接続を受けるのは PPPoE である。
端末から LAN に入る VPN をこのホストで終端したいが、ポートフォワードの印は宛先を
変換した接続だけに付き、ホスト自身が送る返事には効かない。端末が LAN に戻ると、
同じ宛先に接続しても返事は LAN に返す必要がある。

## 決定

WireGuard の応答側を networkd が管理する独立したリンクとし、ゾーンや DNS から参照する。
回線ではない。端末はそのリンクに属し、宣言した公開鍵と重ならない送信元範囲だけを許す。
リンクや端末を削除したら受け付けも止める。受信も転送も自動許可しない。
秘密鍵は外部ファイルから networkd にだけ渡し、表示しない。鍵が無効なら適用を拒む。

回線を指定したときは外側のパケットにソケットで印を付け、IPv4 のポートフォワードと
回線ごとの印と表を共用する。同じ印でまず main の既定以外の経路を優先し、LAN 内の
端末に届くようにする。出力時の接続追跡からの印の復元は採らない。追跡が切れた後に
こちらから送ると別回線に出て、相手が接続先をそちらへ移すおそれがある。

### 本 ADR で決定しないこと

端末の設定は端末の管理者に、許可する通信は FirewallPolicy の管理者に委ねる。

## 帰結

既に同じ組があれば番号を増やさずに済む。共用する転送の返事にも main の特定経路が優先する。
直結経路に限るので拠点間接続はできない。PPPoE の再接続中は表の既定経路が消えて
main に落ち得る。これは回線断の対策ではない。

## Related ADRs

- [ADR 0002: 設定スキーマの形](0002-configuration-schema.md)
- [ADR 0012: /etc/systemd/network に何を書くか](0012-networkd-rendering.md)
- [ADR 0020: ポートフォワードの戻りを、届いた回線に戻す](0020-port-forward-reply-on-arrival-uplink.md)

## References

- `config/example.yaml` — PPPoESession, DSLiteTunnel (2026-12-24)
- `internal/config/derive.go` — deriveForwardReturns (2026-12-24)
- `internal/render/nftables/render.go` — prerouting_mark (2026-12-24)
