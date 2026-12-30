#!/bin/bash
# Script instalasi Jentera. File ini adalah template: Jentera mengisi @@...@@
# untuk satu server, lalu user menjalankannya dengan
#
#   curl -fsSL https://jentera.contoh.id/s/TOKEN | sudo bash
#
# Satu server bisa dipakai beberapa Jentera. Masing-masing punya folder sendiri di
# /etc/jentera/ID, dan memasang yang satu tidak menyentuh milik yang lain.
#
# Perintah berikut tidak butuh nilai @@...@@, jadi bisa dijalankan dari file ini
# langsung, misalnya kalau Jentera-nya sudah tidak ada:
#
#   sudo bash install.sh daftar
#   sudo bash install.sh cabut ID
#   sudo bash install.sh cabut-semua
#
# Seluruh isi ada di dalam fungsi, sehingga unduhan yang terpotong tidak
# menjalankan apa pun.
set -euo pipefail
umask 022
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

NAME='@@USER@@'
JENTERA_ID='@@JENTERA_ID@@'
JENTERA_NAME='@@JENTERA_NAME@@'
LOGIN_KEY='@@LOGIN_KEY@@'
PERMIT_KEY='@@PERMIT_KEY@@'
SERVER_ID='@@SERVER_ID@@'
VERSION='@@VERSION@@'
DOWNLOAD_URL='@@DOWNLOAD_URL@@'
SHA256_AMD64='@@SHA256_AMD64@@'
SHA256_ARM64='@@SHA256_ARM64@@'

ETC=/etc/jentera
KEYS=/etc/ssh/jentera/authorized_keys
SSHD_CONF=/etc/ssh/sshd_config.d/00-jentera.conf
SUDOERS=/etc/sudoers.d/jentera
HELPER=/usr/local/bin/jentera-sudo

say() { printf '%s\n' "$*"; }
die() { printf 'GAGAL: %s\n' "$*" >&2; exit 1; }

# confirm PERTANYAAN BAWAAN. Stdin dipakai oleh pipe dari curl, jadi jawaban dibaca
# dari terminal. Tanpa terminal, jawabannya adalah BAWAAN.
confirm() {
  local answer='' hint='[y/N]'
  [ "$2" = y ] && hint='[Y/n]'
  if ! (: </dev/tty) 2>/dev/null; then
    say "$1 $hint tidak ada terminal, memakai jawaban bawaan"
    [ "$2" = y ]
    return
  fi
  printf '%s %s ' "$1" "$hint" >/dev/tty
  IFS= read -r answer </dev/tty || answer=''
  case "${answer:-$2}" in [yY]|[yY][aA]) return 0 ;; *) return 1 ;; esac
}

# put MODE FILE menulis stdin ke FILE secara atomik sebagai milik root.
put() {
  local tmp
  tmp="$(mktemp "$2.XXXXXX")"
  cat >"$tmp"
  chown root:root "$tmp"
  chmod "$1" "$tmp"
  mv -f "$tmp" "$2"
}

# newer A B: versi A lebih baru dari B.
newer() {
  [ "$1" != "$2" ] && [ "$(printf '%s\n' "$1" "$2" | sort -V | tail -1)" = "$1" ]
}

# --- Daftar Jentera ---

jenteras() {
  local dir
  for dir in "$ETC"/*/; do
    if [ -f "$dir/login.pub" ]; then basename "$dir"; fi
  done
}

list() {
  local id sudo
  for id in $(jenteras); do
    sudo='tidak aktif'
    [ -f "$ETC/$id/izin.pub" ] && sudo='aktif'
    say "  $id  $(cat "$ETC/$id/nama")  (sudo $sudo, versi $(cat "$ETC/$id/versi"))"
  done
}

# File key dibangun ulang dari semua Jentera yang terdaftar. Komentar key diganti
# dengan ID pemiliknya.
write_login_keys() {
  local id type key
  install -d -o root -g root -m 755 /etc/ssh/jentera
  for id in $(jenteras); do
    read -r type key _ <"$ETC/$id/login.pub"
    say "$type $key jentera:$id"
  done | put 644 "$KEYS"
}

# --- User ---

powerful_groups() {
  id -nG "$NAME" | tr ' ' '\n' |
    grep -xE 'root|sudo|admin|wheel|docker|podman|lxd|incus|incus-admin|libvirt|disk|shadow' | paste -sd ' ' || true
}

prepare_user() {
  local managed='' groups
  [ -f "$ETC/user" ] && managed="$(cat "$ETC/user")"
  if [ -n "$managed" ] && [ "$managed" != "$NAME" ]; then
    die "server ini sudah memakai user $managed untuk Jentera. Pakai nama itu di bagian Lanjutan"
  fi

  if id "$NAME" >/dev/null 2>&1; then
    [ "$(id -u "$NAME")" -ne 0 ] || die "$NAME adalah root"
    groups="$(powerful_groups)"
    if [ -n "$groups" ]; then
      say "PERINGATAN: user $NAME anggota grup $groups."
      say "AI bisa memakai akses itu tanpa persetujuanmu di Jentera."
    fi
    if [ -z "$managed" ]; then
      say "User $NAME sudah ada dan bukan buatan Jentera. Belum ada yang diubah di server."
      say 'Kalau dilanjutkan, key Jentera ditambahkan. Password, grup dan key lamanya tetap.'
      say 'AI akan bekerja sebagai user itu dan bisa membuka semua file miliknya.'
      confirm "Tetap pakai $NAME?" n || die "dibatalkan, tidak ada yang diubah"
    elif [ -f "$ETC/dibuat" ]; then
      usermod --expiredate '' "$NAME" # dimatikan oleh cabut-semua
    fi
    install -d -o root -g root -m 755 "$ETC"
  else
    useradd --create-home --user-group --shell /bin/bash "$NAME"
    # '*' berarti tidak punya password. Bawaan '!' dianggap akun terkunci oleh sshd
    # yang tidak memakai PAM.
    usermod --password '*' "$NAME"
    install -d -o root -g root -m 755 "$ETC"
    # Hanya user dengan catatan ini yang boleh dimatikan atau dihapus saat mencabut.
    say "$NAME" | put 644 "$ETC/dibuat"
    say "User $NAME dibuat, tanpa password"
  fi
  say "$NAME" | put 644 "$ETC/user"

  # Folder socket dibuat dengan hak user itu sendiri. Kalau root yang membuatnya,
  # symlink di home bisa mengarahkan root ke folder lain.
  runuser -u "$NAME" -- mkdir -p -m 700 "$(getent passwd "$NAME" | cut -d: -f6)/.jentera"
}

# --- SSH ---

reload_sshd() {
  local unit
  if [ -d /run/systemd/system ]; then
    for unit in ssh sshd; do
      # Dengan ssh.socket, service yang belum jalan membaca pengaturan baru nanti.
      if systemctl is-active --quiet "$unit.service"; then systemctl reload "$unit.service"; return; fi
    done
  elif [ -f /run/sshd.pid ]; then
    kill -HUP "$(cat /run/sshd.pid)"
  fi
}

effective_sshd() {
  sshd -T -C "user=$NAME,host=localhost,addr=127.0.0.1"
}

# Memeriksa hasil akhir, karena pengaturan lain di server bisa menang atas milik kita.
check_sshd() {
  local effective want
  local wants=("authorizedkeysfile $KEYS$1" 'pubkeyauthentication yes' 'streamlocalbindunlink yes'
    'allowtcpforwarding (yes|remote)' 'allowstreamlocalforwarding (yes|remote)' 'authenticationmethods (any|publickey)')
  if [ -f "$ETC/dibuat" ]; then
    wants+=('authenticationmethods publickey' 'authorizedkeyscommand none' 'trustedusercakeys none' 'permituserrc no'
      'allowtcpforwarding remote' 'permitlisten none' 'allowstreamlocalforwarding remote')
  fi
  sshd -t || return 1
  effective="$(effective_sshd)" || return 1
  for want in "${wants[@]}"; do
    grep -qixE "$want" <<<"$effective" || { say "Pengaturan SSH tidak berlaku: $want"; return 1; }
  done
  if grep -qiE '^(allow|deny)(users|groups) ' <<<"$effective"; then
    say "PERINGATAN: sshd membatasi user yang boleh masuk. Pastikan $NAME diizinkan."
  fi
}

setup_ssh() {
  local backup='' version='' old_keys=''
  install -d -o root -g root -m 755 /etc/ssh/sshd_config.d /run/sshd # sshd -t butuh /run/sshd
  if [ -f "$SSHD_CONF" ]; then
    backup="$(cat "$SSHD_CONF")"
    version="$(sed -n 's/^# Dipasang oleh Jentera, versi //p' "$SSHD_CONF")"
  fi
  # Jentera lain mungkin sudah memasang pengaturan yang lebih baru.
  if [ -n "$version" ] && newer "$version" "$VERSION"; then return; fi

  if [ ! -f "$ETC/dibuat" ]; then
    # Key lama milik user ini harus tetap bisa dipakai login.
    if [ ! -f "$ETC/key-lama" ]; then
      effective_sshd | sed -n 's/^authorizedkeysfile //p' | put 644 "$ETC/key-lama"
    fi
    old_keys="$(cat "$ETC/key-lama")"
    if [ "$old_keys" = none ]; then old_keys=''; else old_keys=" $old_keys"; fi
  fi
  {
    say "# Dipasang oleh Jentera, versi $VERSION"
    say "Match User $NAME"
    say "    AuthorizedKeysFile $KEYS$old_keys"
    say '    StreamLocalBindUnlink yes'
    if [ -f "$ETC/dibuat" ]; then cat <<'CONF'
    AuthorizedKeysCommand none
    TrustedUserCAKeys none
    AuthenticationMethods publickey
    PubkeyAuthentication yes
    PermitUserRC no
    AllowAgentForwarding no
    X11Forwarding no
    # OpenSSH menolak penerusan socket kalau AllowTcpForwarding bernilai no, jadi
    # port TCP ditutup lewat PermitListen.
    AllowTcpForwarding remote
    PermitListen none
    AllowStreamLocalForwarding remote
CONF
    fi
  } | put 644 "$SSHD_CONF"
  if ! check_sshd "$old_keys"; then
    if [ -n "$backup" ]; then
      say "$backup" | put 644 "$SSHD_CONF"
    else
      rm -f /etc/ssh/sshd_config.d/00-jentera.conf /etc/jentera/key-lama
    fi
    die "pengaturan SSH dikembalikan seperti semula"
  fi
  reload_sshd
}

# Key yang dicabut tidak memutus koneksi yang sudah terbuka. sshd tidak mencatat key
# mana yang dipakai tiap koneksi, jadi semuanya diputus, kecuali yang menjalankan
# script ini.
disconnect() {
  local pid=$$ own=' ' p
  while [ "$pid" -gt 1 ]; do
    own+="$pid "
    pid="$(awk '/^PPid:/ {print $2}' "/proc/$pid/status")"
  done
  for p in $(pgrep -f "^sshd(-session)?: $NAME( |@|\$)"); do
    [[ "$own" == *" $p "* ]] || kill "$p" 2>/dev/null || true
  done
}

# --- Jentera ---

register() {
  local dir="$ETC/$JENTERA_ID" others
  others="$(jenteras | grep -vxF "$JENTERA_ID" || true)"
  if [ -n "$others" ]; then
    say 'Server ini juga dipakai Jentera lain, dan pengaturannya tidak diubah:'
    list | grep -v "^  $JENTERA_ID  "
  fi
  if [ -f "$dir/login.pub" ] && { [ "$(cat "$dir/login.pub")" != "$LOGIN_KEY" ] ||
    { [ -f "$dir/izin.pub" ] && [ "$(cat "$dir/izin.pub")" != "$PERMIT_KEY" ]; }; }; then
    say "PERINGATAN: Jentera $JENTERA_ID sudah terpasang dengan kunci yang berbeda."
    confirm "Ganti kunci milik $(cat "$dir/nama")?" n || die "dibatalkan, kunci tidak diubah"
    disable_sudo "$JENTERA_ID" # ditanyakan ulang untuk kunci baru
  fi
  install -d -o root -g root -m 755 "$dir"
  say "$JENTERA_NAME" | put 644 "$dir/nama"
  say "$SERVER_ID" | put 644 "$dir/server-id"
  say "$VERSION" | put 644 "$dir/versi"
  say "$LOGIN_KEY" | put 644 "$dir/login.pub"
  write_login_keys
  say "Kunci login $JENTERA_NAME dipasang, milik root"
}

ask_sudo() {
  say ''
  say "PERINGATAN: izin sudo untuk $JENTERA_NAME"
  say 'Kalau aktif, AI bisa meminta command dijalankan sebagai root.'
  say 'Command yang kamu setujui berkuasa penuh atas server ini.'
  say 'Permintaan bisa kamu setujui di aplikasi web Jentera.'
  say 'Tanpa persetujuanmu, command tidak dijalankan.'
  say ''
  if [ -f "$ETC/$JENTERA_ID/izin.pub" ]; then
    confirm 'Sudo lewat persetujuan sedang aktif. Tetap aktifkan?' y
  else
    confirm 'Aktifkan sudo lewat persetujuan?' n
  fi
}

install_helper() {
  local arch sha tmp installed
  case "$(uname -m)" in
    x86_64) arch=amd64 sha="$SHA256_AMD64" ;;
    aarch64) arch=arm64 sha="$SHA256_ARM64" ;;
    *) die "arsitektur $(uname -m) belum didukung" ;;
  esac
  if installed="$("$HELPER" --version 2>/dev/null)" && newer "$installed" "$VERSION"; then
    say "jentera-sudo $installed sudah terpasang dan lebih baru, tidak diganti"
    return
  fi
  tmp="$(mktemp "$HELPER.XXXXXX")"
  if ! curl -fsSL "$DOWNLOAD_URL-$arch" -o "$tmp" || ! sha256sum --check --status <<<"$sha  $tmp"; then
    rm -f "$tmp"
    die "jentera-sudo gagal diunduh atau isinya tidak cocok, sudo tidak diubah"
  fi
  chown root:root "$tmp"
  chmod 755 "$tmp"
  mv -f "$tmp" "$HELPER"
}

enable_sudo() {
  local tmp
  if ! command -v sudo >/dev/null || ! command -v visudo >/dev/null; then die "sudo belum terpasang di server ini"; fi
  install_helper
  tmp="$(mktemp)"
  say "$NAME ALL=(root) NOPASSWD: $HELPER" >"$tmp"
  visudo -cf "$tmp" >/dev/null || { rm -f "$tmp"; die "aturan sudo tidak valid"; }
  put 440 "$SUDOERS" <"$tmp"
  rm -f "$tmp"
  # Kunci ini yang mengaktifkan sudo untuk Jentera ini, jadi dipasang terakhir.
  say "$PERMIT_KEY" | put 644 "$ETC/$JENTERA_ID/izin.pub"
  say 'Sudo lewat persetujuan aktif'
}

remove_helper() {
  rm -f /etc/sudoers.d/jentera /usr/local/bin/jentera-sudo
}

disable_sudo() {
  rm -f "/etc/jentera/${1:?}/izin.pub"
  # Program dan aturannya dipakai bersama, jadi baru dihapus oleh pemakai terakhir.
  if ! compgen -G "$ETC/*/izin.pub" >/dev/null; then remove_helper; fi
}

# Aturan lain di server, misalnya untuk semua user, akan melewati persetujuan.
warn_other_sudo() {
  local rules
  command -v sudo >/dev/null || return 0
  rules="$(sudo -n -l -U "$NAME" 2>/dev/null | grep -E '^[[:space:]]+\(' | grep -vF "NOPASSWD: $HELPER" || true)"
  [ -z "$rules" ] || say "PERINGATAN: $NAME punya aturan sudo lain yang tidak lewat persetujuan:"$'\n'"$rules"
}

# --- Perintah ---

install_jentera() {
  [[ "$NAME" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "username $NAME tidak valid"
  [[ "$JENTERA_ID" =~ ^[a-z0-9][a-z0-9-]{0,63}$ ]] || die "ID Jentera tidak valid"
  [[ "$JENTERA_NAME" =~ ^[A-Za-z0-9][A-Za-z0-9\ ._-]{0,39}$ ]] || die "nama Jentera tidak valid"
  command -v sshd >/dev/null || die "OpenSSH server belum terpasang"
  prepare_user
  setup_ssh
  register
  if ask_sudo; then enable_sudo; else
    disable_sudo "$JENTERA_ID"
    say 'Sudo tidak aktif'
  fi
  warn_other_sudo
  say ''
  say 'Cocokkan fingerprint ini di Jentera sebelum menekan Connect:'
  local key
  for key in /etc/ssh/ssh_host_*_key.pub; do ssh-keygen -lf "$key"; done
  say "Selesai, versi $VERSION"
}

load_user() {
  [ -f "$ETC/user" ] || die "Jentera belum terpasang di server ini"
  NAME="$(cat "$ETC/user")"
}

remove_jentera() {
  local id="${1:-}" name
  load_user
  if [ -z "$id" ] || ! grep -qxF -- "$id" <<<"$(jenteras)"; then
    say 'Jentera yang terpasang:'
    list
    die "tulis ID yang mau dicabut: cabut ID"
  fi
  name="$(cat "$ETC/$id/nama")"
  disable_sudo "$id"
  rm -rf "/etc/jentera/${id:?}"
  write_login_keys
  say "$name dicabut. Key login dan kunci izinnya sudah tidak berlaku."
  say 'Koneksi SSH yang sudah terbuka masih hidup sampai diputus.'
  if confirm "Putuskan semua koneksi SSH $NAME? Jentera lain perlu tersambung ulang." y; then disconnect; fi
  [ -n "$(jenteras)" ] || say 'Tidak ada Jentera lain. Jalankan cabut-semua untuk membersihkan sisanya.'
}

remove_all() {
  local id
  load_user
  say 'Semua Jentera berikut akan dicabut dari server ini:'
  list
  confirm 'Lanjutkan?' n || die "dibatalkan, tidak ada yang diubah"
  remove_helper
  if [ -f "$ETC/dibuat" ]; then
    # Tanpa pengaturan SSH kita, key yang ditaruh AI di ~/.ssh akan berlaku lagi.
    usermod --expiredate 1 "$NAME"
  fi
  rm -rf /etc/ssh/jentera
  rm -f /etc/ssh/sshd_config.d/00-jentera.conf
  reload_sshd
  if [ ! -f "$ETC/dibuat" ]; then
    disconnect
    rm -rf /etc/jentera
    say "Jentera dicabut. User $NAME bukan buatan Jentera, jadi tidak dihapus."
    say 'Periksa ~/.ssh/authorized_keys miliknya, karena AI bisa menambah key di sana.'
    return
  fi
  for id in $(jenteras); do rm -rf "/etc/jentera/${id:?}"; done
  # Diulang, karena proses bisa berhenti belakangan atau sempat membuat proses baru.
  for _ in {1..20}; do
    pkill -KILL -u "$NAME" || break
    sleep 0.5
  done
  if pgrep -u "$NAME" >/dev/null; then say "PERINGATAN: masih ada proses milik $NAME yang berjalan."; fi
  if confirm "Hapus juga user $NAME beserta seluruh isi home-nya?" n; then
    userdel --remove "$NAME" 2>/dev/null || die "user $NAME tidak bisa dihapus, tetapi sudah tidak bisa masuk"
    rm -rf /etc/jentera
    say "Jentera dan user $NAME dihapus."
  else
    # Catatan di /etc/jentera disimpan, supaya pemasangan berikutnya mengenali user ini.
    say "Jentera dicabut. User $NAME dan file-nya disimpan, tetapi tidak bisa masuk."
  fi
}

main() {
  exec </dev/null
  [ "$(id -u)" -eq 0 ] || die "jalankan dengan sudo"
  exec 9>/run/jentera-install.lock
  flock -n 9 || die "script ini sedang berjalan di terminal lain"
  case "${1:-pasang}" in
    pasang) install_jentera ;;
    daftar) load_user; list ;;
    cabut) remove_jentera "${2:-}" ;;
    cabut-semua) remove_all ;;
    *) die "perintah tidak dikenal: $1" ;;
  esac
}

main "$@"; exit
