#!/bin/bash
# AfterGlow pull-deploy —— systemd timer 每 5 分钟触发，自取 GitHub Release。
# 配套 .github/workflows/deploy.yml（CI 只发布产物，不直连本机）。
# 原则：任何网络失败都静默等下一轮，绝不在这里制造告警噪音。
set -u
API="https://api.github.com/repos/QssssY/AfterGlow-Notes/releases/tags/deploy"
ROOT=/opt/afterglow
STAMP=$ROOT/.deploy-stamp

# 元数据走 api.github.com：小 JSON，跨境拥塞下也通畅
meta=$(curl -fsS --max-time 30 "$API" 2>/dev/null) || exit 0
read -r updated dist_url blog_url server_url <<<"$(python3 -c '
import json, sys
r = json.loads(sys.argv[1])
urls = {a["name"]: a["browser_download_url"] for a in r.get("assets", [])}
print(r.get("updated_at", ""), urls.get("dist.tgz", ""), urls.get("blog.tgz", ""), urls.get("afterglow-server", ""))
' "$meta")"
[ -n "$dist_url" ] && [ -n "$blog_url" ] && [ -n "$server_url" ] || exit 0
if [ -f "$STAMP" ] && [ "$(cat "$STAMP")" = "$updated" ]; then exit 0; fi

echo "[$(date '+%F %T')] 发现新产物（$updated），开始下载"
# 断点续传只对同一 Release 有效：换了 Release 先清半成品 ——
# 不同版本的 tgz 字节不同，旧半成品续上新字节会拼出校验必死的坏包
if [ ! -f /tmp/pull-release ] || [ "$(cat /tmp/pull-release)" != "$updated" ]; then
  rm -f /tmp/pull-blog.tgz /tmp/pull-dist.tgz /tmp/pull-afterglow-server
  echo "$updated" > /tmp/pull-release
fi
# 资产下载走 objects.githubusercontent.com —— 跨境拥塞重灾区。
#
# ⚠️ 硬超时（原来是 --max-time 240）在这条线路上是个死结：实测有效速率约 16KB/s，
# 6.6MB 的 dist.tgz 要 ~13 分钟，240 秒**结构上**下不完 —— 不是运气不好，是每次
# 必然被掐。改成 nginx send_timeout 那种语义：不设总时长上限，但连续 60 秒慢过
# 2KB/s 就判它死了 —— 慢而通的链路给足时间，真断了立刻放手。1800 秒兜底。
# 地板取 2KB/s 而不是 8KB/s：实测这条线路整程就在 8~33KB/s 之间晃（一次完整
# 6.6MB 用了 13 分钟，均速约 8.5KB/s），阈值贴着均速放等于自己给自己下绊子。
#
# ⚠️ curl 报错也不等于文件没下全：-C - 对**已经下全**的文件会要一个越界 Range，
# 得到 416 并以退出码 22 收场。一轮里前一个资产下完、后一个没下动时就是这个局面 ——
# 而 /tmp/pull-release 一致又不清残留，于是那一版永远装不上（实测卡了 693 轮、跨了几天，
# 一直被当成「跨境拥塞」）。所以 curl 失败后先让文件自证：是个完整 tar.gz 就当它成功。
dl() {
  curl -fsSL -C - --speed-limit 2048 --speed-time 60 --max-time 1800 \
    --retry 5 --retry-all-errors -o "$2" "$1" && return 0
  tar -tzf "$2" >/dev/null 2>&1
}
dl_server() {
  curl -fsSL -C - --speed-limit 2048 --speed-time 60 --max-time 1800 \
    --retry 5 --retry-all-errors -o "$2" "$1" && return 0
  chmod +x "$2" 2>/dev/null && "$2" -h >/dev/null 2>&1
}
# 三个产物都要下：首个失败时也继续尝试剩余文件，留给下一轮断点续传
ok=0
dl "$blog_url" /tmp/pull-blog.tgz || ok=1
dl "$dist_url" /tmp/pull-dist.tgz || ok=1
dl_server "$server_url" /tmp/pull-afterglow-server || ok=1
if [ $ok -ne 0 ]; then
  echo "[$(date '+%F %T')] 下载未完成（跨境拥塞），下一轮再试"
  exit 0
fi
tar -tzf /tmp/pull-blog.tgz >/dev/null 2>&1 || { echo "blog.tgz 校验失败"; exit 0; }
tar -tzf /tmp/pull-dist.tgz >/dev/null 2>&1 || { echo "dist.tgz 校验失败"; exit 0; }
chmod +x /tmp/pull-afterglow-server
/tmp/pull-afterglow-server -h >/dev/null 2>&1 || { echo "afterglow-server 校验失败"; exit 0; }

set -e
mkdir -p $ROOT/blog
# 管理台在服务器上改过的内容（src/data、src/content）会被下面的解包盖掉 —— 这条链路每晚
# 定时跑一轮，没回流 git 的改动活不过一天。覆盖前把比上次部署更新的文件备份到
# blog.local/<时间>/，日志里点名；站长看到就拿备份回流仓库。上次同步时间看 blog/.blog-synced 的 mtime（与上面记 Release 版本的 $STAMP 是两回事）
if [ -f $ROOT/blog/.blog-synced ]; then
  changed=$(find $ROOT/blog/src -type f -newer $ROOT/blog/.blog-synced 2>/dev/null || true)
  if [ -n "$changed" ]; then
    keep=$ROOT/blog.local/$(date +%Y%m%d-%H%M%S)
    echo "[$(date '+%F %T')] ⚠ 服务器上有管理台改过、尚未回流 git 的文件，覆盖前已备份到 $keep："
    echo "$changed" | while read -r f; do
      echo "    $f"
      rel=${f#$ROOT/blog/}
      mkdir -p "$keep/$(dirname "$rel")" && cp -p "$f" "$keep/$rel"
    done
  fi
fi
tar -xzf /tmp/pull-blog.tgz -C $ROOT/blog
touch $ROOT/blog/.blog-synced
rm -rf $ROOT/dist.new && mkdir -p $ROOT/dist.new
tar -xzf /tmp/pull-dist.tgz -C $ROOT/dist.new
rm -rf $ROOT/dist.prev
[ -d $ROOT/dist ] && mv $ROOT/dist $ROOT/dist.prev || true
mv $ROOT/dist.new $ROOT/dist
# 服务以 afterglow 账号跑（deploy-setup.sh 建的）：解出来的文件交回给它，管理台才写得动
id -u afterglow >/dev/null 2>&1 && chown -R afterglow:afterglow $ROOT/blog $ROOT/dist
install -m 0755 -o afterglow -g afterglow /tmp/pull-afterglow-server "$ROOT/afterglow-server.new"
cp -p "$ROOT/afterglow-server" "$ROOT/afterglow-server.rollback"
mv -f "$ROOT/afterglow-server.new" "$ROOT/afterglow-server"
restart_failed=0
systemctl restart afterglow || restart_failed=1
healthy=0
if [ "$restart_failed" -eq 0 ]; then
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    if curl -fsS --max-time 3 -o /dev/null http://127.0.0.1/healthz; then
      healthy=1
      break
    fi
    sleep 2
  done
fi
if [ "$healthy" -eq 0 ]; then
  echo "[$(date '+%F %T')] 服务健康检查失败，恢复上一版 Go 服务与站点"
  mv -f "$ROOT/afterglow-server.rollback" "$ROOT/afterglow-server"
  if [ -d "$ROOT/dist.prev" ]; then
    mv "$ROOT/dist" "$ROOT/dist.failed"
    mv "$ROOT/dist.prev" "$ROOT/dist"
    rm -rf "$ROOT/dist.failed"
  fi
  systemctl restart afterglow
  exit 1
fi
rm -f "$ROOT/afterglow-server.rollback"
echo "$updated" > $STAMP
rm -f /tmp/pull-blog.tgz /tmp/pull-dist.tgz /tmp/pull-afterglow-server
echo "[$(date '+%F %T')] 部署完成"
