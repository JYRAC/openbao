#!/bin/sh
# 通信量対策: NetBird の P2P 接続を試さず、中継だけにする
export NB_FORCE_RELAY=true

set -eu

# 暗号化されたシークレット（任意。SECRETS_ENC があるときだけ）の、受け渡しの置き場所（メモリ上。ディスクには、書かない）
if [ -n "${SECRETS_ENC:-}" ]; then
  SECRETS_DIR="${SECRETS_DIR:-/dev/shm}"
  [ -d "$SECRETS_DIR" ] && [ -w "$SECRETS_DIR" ] || SECRETS_DIR=/tmp
  export SECRETS_DIR
fi

# 公開側(0.0.0.0:8200)の入口。OpenBao の起動を待たずに、すぐ受ける(Render が、ポートを見つけられるように)。
# 既定は /healthz だけに応答する。OPENBAO_PUBLIC=open のときだけ、OpenBao 本体に流す(緊急用)。落ちたら、立て直す。
# SECRETS_ENC があるときは、POST /unlock も受ける(下の、復号の待ち)。
( while :; do pubgate; sleep 2; done ) &

# SECRETS_ENC があるときは、パスワードで復号されるまで、ここで待つ(/healthz は、待っている間も、200 を返す)。
# pubgate が、復号した値を、$SECRETS_DIR/openbao-secrets.env に、0600 で書く。読み込んだら、すぐ消す。
# 再起動すると、コンテナが新しくなるので、また、ロック中から始まる。
if [ -n "${SECRETS_ENC:-}" ]; then
  echo "SECRETS: ロック中です。POST /unlock で、パスワードを入力してください"
  while [ ! -s "$SECRETS_DIR/openbao-secrets.env" ]; do sleep 1; done
  : > "$SECRETS_DIR/openbao-unlocked"   # 先に印を付ける(pubgate が、/unlock を閉じたままにするため)
  . "$SECRETS_DIR/openbao-secrets.env"
  rm -f "$SECRETS_DIR/openbao-secrets.env"
  unset SECRETS_ENC
  echo "SECRETS: 復号した値を読み込みました"
fi

# 保存先（Postgres）の接続URLを差し込む（従来どおり。復号のあとで）
sed -i "s|STORAGE_PG_CONNECTION_URL_PLACEHOLDER|${STORAGE_PG_CONNECTION_URL}|g" /openbao/config/openbao.hcl

# プロセスが、生きているか（終了済みで、まだ回収されていないもの = ゾンビ は、生きていないとみなす）
alive() {
  [ -r "/proc/$1/status" ] && ! grep -q '^State:[[:space:]]*Z' "/proc/$1/status"
}

# NetBird（任意。NETBIRD_ENABLED=1 のときだけ）。
# 戻したいときは、NETBIRD_ENABLED を消して、再デプロイするだけで、従来の動きに戻る。
EXTRA_CONFIG=""
NB_PID=""
if [ "${NETBIRD_ENABLED:-0}" = "1" ]; then
  : "${NB_HOSTNAME:?NB_HOSTNAME が必要です}"

  mkdir -p /openbao/tls
  chmod 700 /openbao/tls
  # 証明書と鍵を、環境変数から書き出す。読めなければ、OpenBao 本体は止めずに、NetBird 側だけを無効にする。
  if ( umask 077
       printf '%s' "${NB_TLS_CERT_B64:-}" | base64 -d > /openbao/tls/server.crt &&
       printf '%s' "${NB_TLS_KEY_B64:-}" | base64 -d > /openbao/tls/server.key ) 2>/dev/null &&
     [ -s /openbao/tls/server.crt ] && [ -s /openbao/tls/server.key ]; then
    EXTRA_CONFIG="/openbao/config/netbird.hcl"
    # NetBird 向けに、どの証明書を出すかを、ログに残す（秘密ではない）。
    #   ・差し替えたあとに、ルート署名の証明書（issuer が jyrac Root CA）になったかを、確かめられる
    #   ・フィンガープリントは、make-cert.sh が表示するものと、照合できる
    #   ・期限が 30 日以内なら、警告を出す（年に 1 回の差し替えを、忘れないため）
    if command -v openssl >/dev/null 2>&1; then
      echo "NB_TLS issuer=$(openssl x509 -in /openbao/tls/server.crt -noout -issuer 2>/dev/null | sed 's/^issuer= *//') $(openssl x509 -in /openbao/tls/server.crt -noout -enddate 2>/dev/null) sha256=$(openssl x509 -in /openbao/tls/server.crt -noout -fingerprint -sha256 2>/dev/null | sed 's/^.*=//')"
      openssl x509 -in /openbao/tls/server.crt -noout -checkend 2592000 >/dev/null 2>&1 \
        || echo "NB: NetBird 向けの証明書の期限が、30 日以内です。make-cert.sh で新しく作って、NB_TLS_CERT_B64 と NB_TLS_KEY_B64 を差し替えてください"
    fi
    # NetBird は、背景で起動する（NetBird の不調で、OpenBao 本体を止めないため）
    /netbird-start.sh &
    NB_PID=$!
  else
    echo "NB: NB_TLS_CERT_B64 / NB_TLS_KEY_B64 を読めないため、NetBird 向けの待ち受けを無効にします"
    rm -f /openbao/tls/server.crt /openbao/tls/server.key
  fi
fi

# Casdoor（SSO）への、サーバー側の通信（OIDC ログインの、発見文書、トークン、鍵）は、NetBird 経由で、Casdoor の内部口 A に出す。
#   CASDOOR_NB_ADDR  内部口 A の、NetBird の IP:ポート（Casdoor の固定ピアの IP:8443。IPv4 のみ）。空なら、公開側のまま。
# OpenBao は、発見文書に書かれた公開の URL（https://auth.jyrac.stki.org/...）に通信するので、URL は変えずに、
#   1. nbtcp が、127.0.0.1:443 で受けて、NetBird の SOCKS5 経由で、内部口 A に、バイトをそのまま流す（TLS は終わらせない）。
#   2. 内部口に、TLS 1.3 でつながり、証明書を検証できたと確認してから、/etc/hosts で、この名前を 127.0.0.1 に向ける。
#      （届かないうちは、向けない。公開側のまま。届くまで、繰り返し確認する）
#   3. OpenBao が、Casdoor と直接 TLS で話し、名前 auth.jyrac.stki.org と、システムの信頼する証明書
#      （ルート入り。Dockerfile で追加）で、検証する。検証は、切らない。
# ブラウザが開く認可の URL は、公開のまま（利用者の通信は、内部口を通さない。/etc/hosts は、このコンテナの中だけ）。
if [ -n "$NB_PID" ] && [ -n "${CASDOOR_NB_ADDR:-}" ]; then
  CASDOOR_HOST="${CASDOOR_HOSTNAME:-auth.jyrac.stki.org}"
  nbtcp &
  (
    while :; do
      rc=0
      NB_CHECK_SEC=20 nbtcp --check || rc=$?
      [ "$rc" = 0 ] && break
      if [ "$rc" = 2 ]; then
        # 2 = 設定の誤り(CASDOOR_NB_ADDR の形、証明書のファイル)。繰り返しても、直らない。
        echo "NB: nbtcp の設定に誤りがあります。OIDC の通信は、公開側のままです (CASDOOR_VIA=public)"
        exit 0
      fi
      sleep 10
    done
    if grep -q "[[:space:]]$CASDOOR_HOST\$" /etc/hosts 2>/dev/null; then
      :
    elif echo "127.0.0.1 $CASDOOR_HOST" >> /etc/hosts 2>/dev/null; then
      echo "NB: Casdoor の内部口に届くことを確認しました。OIDC の通信は、NetBird 経由の内部口を使います (CASDOOR_VIA=netbird)"
    else
      echo "NB: /etc/hosts に書けませんでした。OIDC の通信は、公開側のままです (CASDOOR_VIA=public)"
    fi
  ) &
else
  echo "NB: Casdoor へは、公開側でつなぎます (CASDOOR_VIA=public)"
fi

# 通信量の内訳を調べるための一時的な記録(調査が終わったら消す)。10 分ごとに、ログに出すだけ。
#   NET total : コンテナから外に送ったバイト数(全部の合計)
#   NET peer  : NetBird の相手ごとの、受信/送信の累計
(
  set +e
  tx() { awk 'NR>2 { sub(/:/, " "); if ($1 != "lo") t += $10 } END { printf "%.0f", t }' /proc/net/dev; }
  prev=$(tx)
  while :; do
    sleep "${NET_REPORT_SEC:-600}"
    now=$(tx)
    echo "NET total tx_bytes=$((now - prev))"
    prev=$now
    netbird status -d 2>/dev/null | awk '
      /^ [^ ]+:$/        { name = $1; type = "" }
      /Connection type:/ { type = $3 }
      /Transfer status/  { sub(/.*\(received\/sent\):? */, ""); if ($0 != "0 B/0 B") print "NET peer " name " " type " " $0 }'
  done
) &

# 送信先ごとの内訳(調査が終わったら消す)。10 秒ごとに TCP の接続を見て、10 分ごとに
# 「プロセス 相手:ポート バイト数」を出す。UDP と、10 秒未満で閉じる接続の多くは数えられない。
(
  set +e
  n=0
  while :; do
    ss -tinpHO | awk '{
      proc = "?"; b = 0
      if (match($0, /users:\(\("[^"]+/)) proc = substr($0, RSTART + 9, RLENGTH - 9)
      if (match($0, /bytes_sent:[0-9]+/)) b = substr($0, RSTART + 11, RLENGTH - 11)
      if ($5 !~ /^(127\.|\[::1\]|\[::ffff:127\.)/) print "S", $4, $5, proc, b
    }'
    n=$((n + 1))
    [ $((n % 60)) -eq 0 ] && echo REPORT
    sleep 10
  done | awk '
    $1 == "S" {
      k = $2 " " $3; d = $5 - last[k]; if (d < 0) d = $5
      last[k] = $5; sum[$4 " " $3] += d
    }
    $1 == "REPORT" {
      for (x in sum) if (sum[x] > 1000) printf "NET dest %s %.0f\n", x, sum[x]
      split("", sum); fflush()
    }'
) &

BAO_PID=""
start_bao() {
  bao server -config=/openbao/config/openbao.hcl "$@" &
  BAO_PID=$!
}

# 停止の合図は、OpenBao に渡す
trap 'kill -TERM "$BAO_PID" 2>/dev/null || true' TERM INT

if [ -n "$EXTRA_CONFIG" ]; then
  start_bao "-config=$EXTRA_CONFIG"
  # 起動の直後に終了したら（証明書が不正で、待ち受けを作れない、など）、
  # NetBird 向けの待ち受けなしで、起動し直す（OpenBao 本体を、アドオンのために止めない）。
  i=0
  while [ "$i" -lt 8 ]; do
    sleep 1
    alive "$BAO_PID" || break
    i=$((i + 1))
  done
  if ! alive "$BAO_PID"; then
    echo "NB: NetBird 向けの待ち受けを付けた起動に失敗したため、付けずに起動し直します（証明書を確認してください）"
    if [ -n "$NB_PID" ]; then
      kill "$NB_PID" 2>/dev/null || true
    fi
    start_bao
  fi
else
  start_bao
fi

# OpenBao が終わるまで待つ。終了コードは、そのまま返す。
STATUS=0
wait "$BAO_PID" || STATUS=$?
# 停止の合図（trap）で wait が中断されたときは、OpenBao が終わるまで待ち直す
while alive "$BAO_PID"; do
  wait "$BAO_PID" || STATUS=$?
done
exit "$STATUS"
