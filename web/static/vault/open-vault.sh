#!/usr/bin/env bash
# Opens this SimpleDrive vault with the age command alone. Run it with: bash open-vault.sh
[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"
set -u
set +x

usage() {
  cat <<'EOF'
Usage: bash open-vault.sh [options] [name]

Asks for the vault's passcode and opens its files, read-only, in a folder that is kept in
memory and disappears when you close it. Files dropped into a backup vault's folder are
encrypted and added to the vault. Nothing already in a vault is ever changed.

These save decrypted copies in a new folder in your home folder instead:
  name           only the files whose name contains this, e.g. 20261224 or "*.pdf"
  --all          everything, without asking
  --to FOLDER    in a new folder inside FOLDER

  --list         list the files and stop
  --recovery     use the recovery code instead of the password
  --key FILE     use a downloaded recovery key file instead of the passcode
EOF
}

die() {
  printf '\n%s\n' "$*" >&2
  exit 1
}

secret=passcode
key_file=
parent=$HOME
to_disk=
mode=ask
filter=
while [ $# -gt 0 ]; do
  case $1 in
  -h | --help) usage && exit 0 ;;
  --all) mode=all ;;
  --list) mode=list ;;
  --recovery) secret=recovery ;;
  --key | --to)
    [ $# -gt 1 ] || die "$1 needs a value."
    if [ "$1" = --key ]; then secret="file" key_file=$2; else parent=$2 to_disk=1; fi
    shift
    ;;
  -*) usage >&2 && exit 2 ;;
  *) mode=match filter=$1 ;;
  esac
  shift
done

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P) || die "Can't read this folder."

# A double-click may start this with no window to ask for the passcode in.
if [ ! -t 0 ] && [ -z "${OPEN_VAULT_RELAUNCHED:-}" ] && [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
  export OPEN_VAULT_RELAUNCHED=1
  for term in x-terminal-emulator gnome-terminal konsole xfce4-terminal xterm; do
    command -v "$term" >/dev/null 2>&1 || continue
    case $term in
    gnome-terminal) exec "$term" -- bash "$here/open-vault.sh" ;;
    xfce4-terminal) exec "$term" -x bash "$here/open-vault.sh" ;;
    *) exec "$term" -e bash "$here/open-vault.sh" ;;
    esac
  done
fi

# A window that a double-click opened closes with the script, taking its last message along.
own_window=
if [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ]; then
  leader=$(ps -o sid= -p $$ 2>/dev/null | tr -d ' ')
  case $(ps -o args= -p "${leader:-0}" 2>/dev/null) in *open-vault.sh*) own_window=1 ;; esac
fi
pause() {
  [ -n "${own_window}${OPEN_VAULT_RELAUNCHED:-}" ] || return 0
  printf '\nPress Enter to close.'
  read -r _
}
trap pause EXIT

if [ -f "$here/backup-vault.key.age" ]; then
  kind=backup
elif [ -f "$here/vault.key.age" ] || [ -f "$here/vault.recovery.age" ]; then
  kind=regular
else
  die "There is no vault key in this folder. Keep open-vault.sh inside the vault it opens."
fi

# ── Installing age ───────────────────────────────────────────────────────────

install_age() {
  local cmd
  local sudo=
  [ "$(id -u)" = 0 ] || sudo="sudo "
  if command -v apt-get >/dev/null 2>&1; then
    cmd="${sudo}apt-get install -y age"
  elif command -v dnf >/dev/null 2>&1; then
    cmd="${sudo}dnf install -y age"
  elif command -v pacman >/dev/null 2>&1; then
    cmd="${sudo}pacman -S --needed --noconfirm age"
  elif command -v zypper >/dev/null 2>&1; then
    cmd="${sudo}zypper --non-interactive install age"
  elif command -v apk >/dev/null 2>&1; then
    cmd="${sudo}apk add age"
  elif command -v brew >/dev/null 2>&1; then
    cmd="brew install age"
  else
    die "This needs the free \"age\" program. Get it from https://github.com/FiloSottile/age/releases
then run this again."
  fi
  echo "Opening a vault needs the free \"age\" program, which isn't installed."
  printf 'Install it now with: %s ? [Y/n] ' "$cmd"
  local answer=n
  read -r answer || answer=n
  case $answer in
  [nN]*) die "Nothing was opened. Install age with: $cmd" ;;
  esac
  # Word splitting is wanted: cmd is one of the fixed commands above.
  # shellcheck disable=SC2086
  $cmd
  hash -r
  command -v age >/dev/null 2>&1 || die "age could not be installed. Try: $cmd
or download it from https://github.com/FiloSottile/age/releases"
  echo
}
command -v age >/dev/null 2>&1 || install_age

# From here on: files are private to this user, and a crash leaves no memory dump behind.
user_umask=$(umask)
umask 077
ulimit -c 0

# ── Unlocking ────────────────────────────────────────────────────────────────

# The key lives only in this variable. It is never exported, written out or passed as an argument.
key=
said=

# Sets key from text holding an age identity line; everything else in the text is dropped.
take_key() {
  local line
  while IFS= read -r line || [ -n "$line" ]; do
    line=${line%$'\r'}
    case $line in
    AGE-SECRET-KEY-*) key=$line && return 0 ;;
    esac
  done < <(printf '%s' "$1")
  return 1
}

# age asks for the passcode itself, straight from the terminal, so this script never sees it.
unlock_with() {
  local out
  if out=$(age -d "$1" 2>&1); then
    take_key "$out" && return 0
    said="it doesn't contain an age key"
    return 1
  fi
  said=$out
  return 1
}

unlock() {
  local file what answer
  while [ -z "$key" ]; do
    case $secret in
    file)
      if [ -r "$key_file" ] && take_key "$(cat -- "$key_file")"; then return; fi
      echo "\"$key_file\" isn't a readable recovery key file."
      ;;
    *)
      if [ $kind = backup ]; then
        file=backup-vault.key.age what=passcode
      elif [ $secret = recovery ]; then
        file=vault.recovery.age what="recovery code"
      else
        file=vault.key.age what=password
      fi
      echo "Type the vault's $what (nothing shows while you type)."
      unlock_with "$here/$file" && return
      case $said in
      *"incorrect passphrase"*) echo "Wrong $what." ;;
      *"/dev/tty"* | *"not a terminal"*) die "Run this in a terminal: bash open-vault.sh" ;;
      *) echo "Could not open $file. It may be damaged: ${said%%$'\n'*}" ;;
      esac
      ;;
    esac
    if [ $kind = backup ]; then
      printf 'Press Enter to try again, k to use a recovery key file, or q to quit: '
    else
      printf 'Press Enter to try the password, r for the recovery code, or q to quit: '
    fi
    read -r answer || exit 1
    case $answer in
    [qQ]*) exit 1 ;;
    [rR]*) [ $kind = regular ] && secret=recovery ;;
    [kK]*)
      printf 'Recovery key file: '
      IFS= read -r key_file || exit 1
      # A path pasted or dropped into a terminal often arrives quoted.
      key_file=${key_file#[\'\"]}
      key_file=${key_file%[\'\"]}
      secret="file"
      ;;
    *) secret=passcode ;;
    esac
  done
}

decrypt() { age -d -i <(printf '%s\n' "$key") "$1"; }

# ── Reading the vault ────────────────────────────────────────────────────────

paths=()   # encrypted file, relative to the vault
names=()   # where it goes once opened, relative to the output folder
folders=() # empty folders to recreate
plain=()   # files in a backup vault that were never encrypted

# Turns the index into tab-separated lines. Strings are split on quotes, so size stays linear.
parse_index() {
  LC_ALL=C awk '
    function hex(s, i, n) {
      n = 0
      for (i = 1; i <= length(s); i++) n = n * 16 + index("0123456789abcdef", tolower(substr(s, i, 1))) - 1
      return n
    }
    function decode(s, out, i, c, n) {
      out = ""
      while ((i = index(s, "\\")) > 0) {
        out = out substr(s, 1, i - 1)
        c = substr(s, i + 1, 1)
        if (c == "u") {
          n = hex(substr(s, i + 2, 4))
          s = substr(s, i + 6)
          if (n < 32 || (n >= 55296 && n < 57344)) out = out "_"
          else if (n < 128) out = out sprintf("%c", n)
          else if (n < 2048) out = out sprintf("%c%c", 192 + int(n / 64), 128 + n % 64)
          else out = out sprintf("%c%c%c", 224 + int(n / 4096), 128 + int(n / 64) % 64, 128 + n % 64)
        } else {
          out = out (index("bfnrt", c) ? "_" : c)
          s = substr(s, i + 2)
        }
      }
      return out s
    }
    function safe(part) {
      gsub(/[\001-\037\177\/]/, "_", part)
      return (part == "" || part == "." || part == "..") ? "_" : part
    }
    function safe_dir(d, parts, n, i, out) {
      n = split(d, parts, "/")
      out = ""
      for (i = 1; i <= n; i++) if (parts[i] != "") out = out safe(parts[i]) "/"
      return out
    }
    BEGIN { RS = "\""; depth = 0; quoted = 0 }
    quoted {
      text = text $0
      match($0, /\\*$/)
      if (RLENGTH % 2) { text = text "\""; next }
      quoted = 0
      if (want_key) {
        key[depth] = decode(text)
        if (depth == 1 && key[1] == "files") found = 1
        if (depth == 2 && key[1] == "dirs") print "D\t\t" safe_dir(key[2])
      } else if (depth == 3 && key[1] == "files") {
        if (key[3] == "name") name = decode(text)
        if (key[3] == "dir") dir = decode(text)
      }
      next
    }
    {
      n = length($0)
      for (i = 1; i <= n; i++) {
        c = substr($0, i, 1)
        if (c == "{") { depth++; want_key = 1; if (depth == 3) { name = ""; dir = "" } }
        else if (c == ":") want_key = 0
        else if (c == ",") want_key = 1
        else if (c == "}") {
          if (depth == 3 && key[1] == "files" && key[2] ~ /^[0-9A-Za-z]+$/)
            print "F\t" key[2] "\t" safe_dir(dir) safe(name)
          depth--
        }
      }
      quoted = 1
      text = ""
    }
    END { exit !(found && depth == 0) }
  '
}

read_regular() {
  local index lines='' tag=$'\t' type id name file
  for index in index.age index.previous.age none; do
    [ $index = none ] && break
    [ -f "$here/$index" ] || continue
    if lines=$(set -o pipefail; decrypt "$here/$index" 2>/dev/null | parse_index); then break; fi
    lines=
  done
  case $index in
  index.previous.age)
    echo "The list of file names (index.age) is missing or damaged, so the previous one is used."
    echo "Anything added since then shows up under its code instead of its name."
    ;;
  none)
    echo "The list of file names (index.age) is missing or damaged, and there is no usable backup"
    echo "of it. The files still open, but under codes instead of their names."
    ;;
  esac
  while IFS= read -r file; do
    [ -n "$file" ] || continue
    type=${file%%"$tag"*} file=${file#*"$tag"}
    id=${file%%"$tag"*} name=${file#*"$tag"}
    if [ "$type" = D ]; then
      folders+=("$name")
    else
      paths+=("$id")
      names+=("$name")
    fi
  done < <(printf '%s\n' "$lines" | LC_ALL=C sort -t "$tag" -k3)
  while IFS= read -r id; do
    [ -f "$here/$id" ] || continue
    paths+=("$id")
    names+=("unnamed files/$id")
  done < <(LC_ALL=C comm -23 \
    <(cd "$here" && printf '%s\n' * | grep -xE '[0-9a-f]{32}' | LC_ALL=C sort) \
    <(printf '%s\n' ${paths[@]+"${paths[@]}"} | LC_ALL=C sort))
}

read_backup() {
  local file rel
  while IFS= read -r -d '' file; do
    rel=${file#"$here"/}
    case $rel in
    backup-vault.key.age | backup-vault.pub | open-vault.sh | .browser-unlock-off | *.tmp) continue ;;
    *.age)
      paths+=("$rel")
      names+=("${rel%.age}")
      ;;
    *) plain+=("$rel") ;;
    esac
  done < <(find "$here" -type f -print0 | LC_ALL=C sort -z)
}

# ── Listing ──────────────────────────────────────────────────────────────────

if stat -c %s / >/dev/null 2>&1; then
  size_of() { stat -c %s -- "$1"; }
else
  size_of() { stat -f %z -- "$1"; }
fi

human() {
  awk -v b="$1" 'BEGIN {
    split("B KB MB GB TB", u, " ")
    for (i = 1; b >= 1024 && i < 5; i++) b /= 1024
    printf (i == 1 ? "%d %s" : "%.1f %s"), b, u[i]
  }'
}

# A name can hold terminal control codes, which must not reach the screen as such.
show() { printf '%s' "${1//[[:cntrl:]]/?}"; }

list_files() {
  local i file
  printf '\n%s file(s) in "%s":\n\n' "${#paths[@]}" "$(show "${here##*/}")"
  for ((i = 0; i < ${#paths[@]}; i++)); do
    file=$here/${paths[i]}
    if [ -f "$file" ]; then
      printf '  %9s  %s  %s\n' "$(human "$(size_of "$file")")" \
        "$(date -r "$file" '+%Y-%m-%d %H:%M' 2>/dev/null)" "$(show "${names[i]}")"
    else
      printf '  %9s  %16s  %s\n' missing "" "$(show "${names[i]}")"
    fi
  done
  if [ ${#plain[@]} -gt 0 ]; then
    printf '\nNot encrypted, so there is nothing to open. You can use these as they are:\n'
    for file in "${plain[@]}"; do printf '  %s\n' "$(show "$file")"; done
  fi
  echo
}

# ── Opening ──────────────────────────────────────────────────────────────────

# Opened files must not be synced, so the Drive's own folder is looked up as well as this vault's.
inside_drive() {
  local at=$1 conf=${XDG_CONFIG_HOME:-$HOME/.config}/simpledrive/sync.json drive=
  [ "$(uname)" = Darwin ] && conf="$HOME/Library/Application Support/simpledrive/sync.json"
  if [ -r "$conf" ]; then
    drive=$(sed -n 's/.*"dir"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$conf" | head -n 1)
    drive=$(cd "$drive" 2>/dev/null && pwd -P)
  fi
  while :; do
    [ "$at" = "$here" ] && return 0
    [ -n "$drive" ] && [ "$at" = "$drive" ] && return 0
    [ -e "$at/.stfolder" ] && return 0
    [ "$at" = / ] && return 1
    at=$(dirname "$at")
  done
}

out=
part=
make_out() {
  local base n=2
  [ -z "$out" ] || return 0
  base=$(cd "$parent" 2>/dev/null && pwd -P) || die "\"$parent\" isn't a folder."
  if inside_drive "$base"; then
    die "\"$base\" is inside your Drive, so opened files would be synced unencrypted.
Pick a folder outside it: bash open-vault.sh --to /some/other/folder"
  fi
  base="${base%/}/Opened - ${here##*/}"
  out=$base
  # mkdir refuses an existing name, so opened files never mix with anything already there.
  while ! mkdir -m 700 "$out" 2>/dev/null; do
    [ -e "$out" ] || die "Can't create a folder in \"$parent\"."
    out="$base $n"
    n=$((n + 1))
  done
  part=$out/.opening.$$.part
}

free_name() {
  local want=$1 dir=${1%/*} file=${1##*/} stem ext='' n=2
  stem=$file
  case $file in ?*.*) stem=${file%.*} ext=.${file##*.} ;; esac
  while [ -e "$want" ] || [ -L "$want" ]; do
    want="$dir/$stem ($n)$ext"
    n=$((n + 1))
  done
  printf '%s' "$want"
}

matches() {
  shopt -s nocasematch
  # Tried as typed first: a name may contain [ or ? itself.
  # shellcheck disable=SC2053
  if [[ $1 == *"$2"* || $1 == *$2* ]]; then
    shopt -u nocasematch
    return 0
  fi
  shopt -u nocasematch
  return 1
}

open_files() {
  local want=$1 i file target reason opened=0 failed=0
  for ((i = 0; i < ${#paths[@]}; i++)); do
    [ -z "$want" ] || matches "${names[i]}" "$want" || continue
    if [ -n "$in_memory" ] && [ -n "${loaded[${paths[i]}]:-}" ]; then
      opened=$((opened + 1))
      continue
    fi
    make_out
    file=$here/${paths[i]}
    printf '  %s\n' "$(show "${names[i]}")"
    if [ ! -f "$file" ]; then
      echo "    SKIPPED: its data is missing from the vault folder (${paths[i]})."
      failed=$((failed + 1))
      continue
    fi
    if reason=$({ mkdir -p "$(dirname "$out/${names[i]}")" && decrypt "$file" >"$part"; } 2>&1); then
      target=$(free_name "$out/${names[i]}")
      if mv -- "$part" "$target"; then
        touch -r "$file" "$target" 2>/dev/null
        if [ -n "$in_memory" ]; then
          loaded[${paths[i]}]=1
          chmod 400 "$target"
        fi
        opened=$((opened + 1))
        continue
      fi
      reason="it could not be saved"
    fi
    rm -f -- "$part"
    failed=$((failed + 1))
    echo "    SKIPPED: could not be opened. It may be damaged. (${reason%%$'\n'*})"
  done
  if [ $((opened + failed)) = 0 ] && [ -n "$want" ]; then
    echo "No file name matches \"$(show "$want")\"."
    return 1
  fi
  if [ -z "$want" ] && [ ${#folders[@]} -gt 0 ]; then
    make_out
    for file in "${folders[@]}"; do mkdir -p "$out/$file"; done
  fi
  echo
  echo "Opened $opened file(s)."
  [ $failed = 0 ] || echo "$failed file(s) could NOT be opened. See SKIPPED above."
  [ -z "$out" ] || [ -n "$in_memory" ] || printf 'They are in: %s\n' "$out"
  [ $failed = 0 ]
}

shown=
show_folder() {
  [ -n "$out" ] && [ -z "$shown" ] && [ -n "${DISPLAY:-}${WAYLAND_DISPLAY:-}" ] || return 0
  command -v xdg-open >/dev/null 2>&1 || return 0
  shown=1
  # In its own session, so the file manager outlives this window.
  setsid xdg-open "$out" </dev/null >/dev/null 2>&1 &
}

offer_delete() {
  local answer=
  [ -n "$out" ] || return 0
  printf '\nThe opened copies are not encrypted. Delete them now? [y/N] '
  read -r answer || echo
  case $answer in
  [yY]*)
    rm -rf -- "$out"
    echo "Deleted."
    ;;
  *) printf 'Kept. Delete this folder when you are done with it:\n  %s\n' "$out" ;;
  esac
}

# ── In memory ────────────────────────────────────────────────────────────────

in_memory= # set while files are being opened into memory rather than onto the disk
mem_root=  # private folder in memory, removed on the way out
mem_out=   # the folder inside it that the user sees
mem_in=    # where opened files go: a locked folder in mem_out, or all of it for a regular vault
mem_in_id=
watching=
lost=()    # what closing now would throw away
pending=0  # files still arriving
taken_from= # where the file now being added was dropped
retry=

# Prints the roomiest folder that lives in memory, if this system has one.
memory_dir() {
  local dir free best='' most=0
  [ "${BASH_VERSINFO[0]}" -ge 5 ] || [ "${BASH_VERSINFO[0]}.${BASH_VERSINFO[1]}" = 4.4 ] || return 1
  [ -r /proc/meminfo ] && find / -maxdepth 0 -printf '' 2>/dev/null || return 1
  for dir in /dev/shm "${XDG_RUNTIME_DIR:-}"; do
    [ -n "$dir" ] && [ -w "$dir" ] && [ "$(stat -f -c %T "$dir" 2>/dev/null)" = tmpfs ] || continue
    free=$(df -Pk "$dir" | awk 'NR == 2 { print $4 }')
    [ "${free:-0}" -gt "$most" ] && most=$free best=$dir
  done
  [ -n "$best" ] && printf '%s' "$best"
}

# Half of what is free, so that opening a vault can't starve the rest of the computer.
memory_room() {
  { df -Pk "$mem_root"; cat /proc/meminfo; } | awk '
    NR == 2 { room = $4 * 0.9 }
    $1 == "MemAvailable:" && $2 / 2 < room { room = $2 / 2 }
    END { printf "%.0f", room * 1024 }'
}

size_matching() {
  local i total=0
  for ((i = 0; i < ${#paths[@]}; i++)); do
    [ -f "$here/${paths[i]}" ] && [ -z "${loaded[${paths[i]}]:-}" ] || continue
    [ -z "$1" ] || matches "${names[i]}" "$1" || continue
    total=$((total + $(size_of "$here/${paths[i]}")))
  done
  printf '%s' "$total"
}

stamp() { find "$1" -maxdepth 0 -printf '%s %T@' 2>/dev/null; }

# Locked folders make the file manager itself refuse to delete, replace or rename anything.
unlock_folder() { find "$mem_in" -type d -exec chmod 700 {} + 2>/dev/null; }
lock_folder() { find "$mem_in" -depth -type d -exec chmod 500 {} + 2>/dev/null; }

being_written() {
  local fd
  while IFS= read -r -d '' fd; do
    # The last octal digit of the flags is the access mode: 1 and 2 can write.
    grep -q '^flags:.*[12]$' "${fd/\/fd\///fdinfo/}" 2>/dev/null && return 0
  done < <(find -L /proc/[0-9]*/fd -maxdepth 1 -samefile "$1" -print0 2>/dev/null)
  return 1
}

# Prints a free name for a new file. The vault's own files must never be shadowed or replaced.
free_sealed_name() {
  local rel=$1 dir='' stem ext='' n=2 try
  case $rel in */*) dir=${rel%/*}/ ;; esac
  stem=${rel##*/}
  try=$stem
  case $stem in ?*.*) ext=.${stem##*.} stem=${stem%.*} ;; esac
  while [ -e "$here/$dir$try.age" ] || [ -L "$here/$dir$try.age" ] ||
    case $try in backup-vault.key | vault.key | vault.recovery | index | index.previous) ;; *) false ;; esac; do
    try="$stem ($n)$ext"
    n=$((n + 1))
  done
  printf '%s' "$dir$try.age"
}

# Puts a file that was being added back where it was dropped.
release() {
  [ -n "$taken_from" ] || return 0
  mkdir -p "$(dirname "$taken_from")"
  [ ! -e "$mem_root/adding" ] || mv -n -- "$mem_root/adding" "$(free_name "$taken_from")"
  taken_from=
}

# seal FILE STAMP: encrypts FILE into the vault, and proves it opens before it gets its name.
seal() {
  local file=$1 was=$2 rel=${1#"$mem_out"/} from=$mem_root/adding target tmp err
  # Taken away first, so that saving the same name again makes a new file instead of being lost.
  taken_from=$file
  mv -T -- "$file" "$from" 2>/dev/null || { taken_from='' && return 2; }
  if [ "$(stamp "$from")" != "$was" ]; then
    release
    return 2
  fi
  target=$here/$(free_sealed_name "$rel")
  tmp=$target.$$.tmp
  # Without this check, a vault on an unplugged disk would be recreated as an ordinary folder.
  if [ ! -f "$here/backup-vault.key.age" ]; then
    err="the vault's folder is gone"
  elif err=$({
    umask "$user_umask"
    mkdir -p "$(dirname "$target")" &&
      age -e -i <(printf '%s\n' "$key") <"$from" >"$tmp"
  } 2>&1); then
    err="the encrypted copy didn't match"
    if decrypt "$tmp" 2>/dev/null | cmp -s - "$from"; then
      sync "$tmp" 2>/dev/null
      err="it could not be saved"
      mv -n -- "$tmp" "$target"
      if [ ! -e "$tmp" ] && [ -f "$target" ]; then
        taken_from=
        rel=${target#"$here"/}
        rel=${rel%.age}
        unlock_folder
        mkdir -p "$(dirname "$mem_in/$rel")" && target=$(free_name "$mem_in/$rel") &&
          mv -n -- "$from" "$target" && chmod 400 "$target"
        lock_folder
        printf '  Added to the vault: %s\n' "$(show "$rel")"
        return 0
      fi
    fi
  fi
  rm -f -- "$tmp" 2>/dev/null
  release
  printf '  NOT added: %s (%s)\n' "$(show "$rel")" "$(show "${err%%$'\n'*}")"
  return 1
}

downloading() {
  [ -n "$(find "$mem_out" \( -name '*.part' -o -name '*.crdownload' \) -print -quit 2>/dev/null)" ]
}

notice() {
  [ -z "${noticed[$1]:-}" ] || return 0
  noticed[$1]=1
  printf '  %s: %s\n' "$(show "${1#"$mem_out"/}")" "$2"
}

# The locked folder can still be renamed. Its files must not be mistaken for new ones.
restore_folder() {
  local moved
  [ ! -d "$mem_in" ] || return 0
  moved=$(find "$mem_out" -maxdepth 1 -inum "$mem_in_id" 2>/dev/null)
  if [ -n "$moved" ]; then mv -T -- "$moved" "$mem_in"; else mkdir -p "$mem_in" && lock_folder; fi
  mem_in_id=$(find "$mem_in" -maxdepth 0 -printf '%i')
}

# Clears the empty folders that added files leave behind, but not in the middle of a copy.
tidy() {
  local dir
  for dir in "$mem_out"/*/; do
    [ "$dir" = "$mem_in/" ] || [ -L "${dir%/}" ] ||
      find "$dir" -depth -type d -empty -mmin +0.2 -delete 2>/dev/null
  done
}

# scan [final]: takes in whatever has finished arriving, and notes what closing would lose.
scan() {
  local final=${1:-} type size time file now
  pending=0 lost=()
  [ $kind = backup ] || return 0
  restore_folder
  while IFS= read -r -d '' type && IFS= read -r -d '' size && IFS= read -r -d '' time &&
    IFS= read -r -d '' file; do
    now="$size $time"
    if [ "$type" != f ]; then
      notice "$file" "links and special files aren't added."
      lost+=("$file")
      continue
    fi
    case ${file##*/} in
    .goutputstream-* | .~lock.*'#' | .fuse_hidden* | .directory) continue ;;
    *.part | *.crdownload | *.tmp)
      lost+=("$file")
      continue
      ;;
    esac
    # Browsers hold the final name with an empty file until the download is complete.
    if [ "$size" = 0 ] && { [ -z "$final" ] || downloading; }; then continue; fi
    if [ "${arriving[$file]:-}" != "$now" ]; then
      arriving[$file]=$now
      pending=$((pending + 1)) progress=1
      continue
    fi
    if being_written "$file"; then
      pending=$((pending + 1))
      lost+=("$file")
      continue
    fi
    if [ "${failed_at[$file]:-}" = "$now" ] && [ -z "$retry" ]; then
      lost+=("$file")
      continue
    fi
    seal "$file" "$now"
    case $? in
    1) failed_at[$file]=$now lost+=("$file") ;;
    2) pending=$((pending + 1)) progress=1 ;;
    esac
  done < <(find "$mem_out" -mindepth 1 -inum "$mem_in_id" -prune -o ! -type d \
    -printf '%y\0%s\0%T@\0%p\0' 2>/dev/null)
  [ $pending -gt 0 ] || tidy
}

# Takes in the last files, waiting for any still being copied unless they have stalled.
last_scan() {
  local stalled=0 told=
  while :; do
    progress=
    retry=1
    [ $stalled = 0 ] || retry=
    scan final
    retry=
    [ $pending -gt 0 ] || return 0
    if [ -n "$progress" ]; then stalled=0; else stalled=$((stalled + 1)); fi
    [ $stalled -lt 15 ] || return 0
    [ $stalled != 2 ] || [ -n "$told" ] || { told=1 && echo "Waiting for files that are still being copied..."; }
    sleep 0.6
  done
}

save_to_disk() {
  local answer=
  printf 'That needs %s, and only %s fits in memory.\n' "$(human "$2")" "$(human "$3")"
  printf 'Save it in your home folder instead? You would delete it yourself. [y/N] '
  read -r answer || echo
  case $answer in [yY]*) ;; *) return 0 ;; esac
  in_memory='' out='' part='' shown=''
  open_files "$1"
  show_folder
  offer_delete
  in_memory=1 out=$mem_in part=$mem_root/part
}

load() {
  local need room
  need=$(size_matching "$1") room=$(memory_room)
  if [ "$need" -gt "$room" ]; then
    [ -z "$1" ] || save_to_disk "$1" "$need" "$room"
    return 1
  fi
  unlock_folder
  open_files "$1" || status=1
  lock_folder
}

prompt() {
  [ -n "$everything" ] || echo "Type part of a name to open those files."
  echo "Press Enter here to close the folder."
}

open_in_memory() {
  local dir line file everything=''
  dir=$(memory_dir) && mem_root=$(mktemp -d "$dir/open-vault.XXXXXX" 2>/dev/null) || return 1
  mem_root=$(cd "$mem_root" && pwd -P)
  if [ $kind = backup ]; then
    mem_out="$mem_root/${here##*/} (add only)"
    mem_in="$mem_out/Already in the vault (read-only)"
  else
    mem_out="$mem_root/${here##*/} (read-only)"
    mem_in=$mem_out
  fi
  mkdir -p "$mem_in" || return 1
  mem_in_id=$(find "$mem_in" -maxdepth 0 -printf '%i')
  declare -gA arriving=() failed_at=() noticed=() loaded=()
  in_memory=1 out=$mem_in part=$mem_root/part
  if [ ${#paths[@]} = 0 ] || [ "$(size_matching "")" -le "$(memory_room)" ]; then
    everything=1
    [ ${#paths[@]} = 0 ] && [ ${#folders[@]} = 0 ] || load ""
  else
    echo "This vault is too big to open all at once."
  fi
  lock_folder
  watching=1
  printf '\nThe vault is open in: %s\n' "$mem_out"
  if [ $kind = backup ]; then
    echo "Drop files there to add them. What is already in the vault is read-only."
  else
    echo "It is read-only. To add files, use SimpleDrive."
  fi
  echo
  prompt
  show_folder
  while :; do
    if IFS= read -r -t 1 line; then
      if [ -n "$line" ] && [ "$line" != q ]; then
        [ -n "$everything" ] || load "$line"
        prompt
        continue
      fi
    elif [ $? -gt 128 ]; then
      scan
      continue
    else
      line=eof
    fi
    last_scan
    [ ${#lost[@]} -gt 0 ] && [ "$line" != eof ] || break
    printf '\nNot added to the vault:\n'
    for file in "${lost[@]}"; do printf '  %s\n' "$(show "${file#"$mem_out"/}")"; done
    printf 'Press Enter to go back, or type x to close and lose them: '
    IFS= read -r line || break
    case $line in [xX]*) lost=() && break ;; esac
    prompt
  done
  close_memory
  own_window=
  unset OPEN_VAULT_RELAUNCHED
}

close_memory() {
  local file keep=
  [ -n "$mem_root" ] || return 0
  # Only a file that should have been added and couldn't be is worth leaving behind.
  if [ ${#lost[@]} -gt 0 ]; then
    for file in "${lost[@]}"; do [ -z "${failed_at[$file]:-}" ] || keep=1; done
  fi
  unlock_folder
  if [ -n "$keep" ]; then
    printf 'Some files could not be added. Until you restart, they are in: %s\n' "$mem_out"
  else
    rm -rf -- "$mem_root"
    [ -z "$watching" ] || echo "Closed. The folder is gone."
  fi
  mem_root='' part='' watching=''
}

on_exit() {
  local status=$?
  trap '' INT TERM HUP
  if [ -n "$mem_root" ]; then
    release
    [ -z "$watching" ] || last_scan
    close_memory
  fi
  key=
  [ -z "$part" ] || rm -f -- "$part"
  pause
  exit "$status"
}
trap on_exit EXIT
on_signal() {
  trap '' INT TERM HUP
  # The window may already be gone, and writing to it would fail.
  [ "$1" != HUP ] || exec </dev/null >/dev/null 2>&1
  echo
  [ -z "$out" ] || [ -n "$in_memory" ] || printf 'Stopped. Files opened so far are in: %s\n' "$out"
  exit 130
}
for signal in INT TERM HUP; do
  # shellcheck disable=SC2064
  trap "on_signal $signal" "$signal"
done

unlock
if [ $kind = backup ]; then read_backup; else read_regular; fi
list_files

[ $mode = list ] && exit 0
status=0
if [ $mode = ask ] && [ -z "$to_disk" ] && { [ $kind = backup ] || [ ${#paths[@]} != 0 ]; }; then
  open_in_memory && exit $status
fi
if [ ${#paths[@]} = 0 ]; then
  echo "There is nothing to open."
  exit 0
fi

case $mode in
all) open_files "" || status=1 ;;
match) open_files "$filter" || status=1 ;;
*)
  while :; do
    if [ -z "$out" ]; then
      printf 'Press Enter to open everything, type part of a name to open only that, or q to quit: '
    else
      printf 'Type part of another name to open more, or press Enter to finish: '
    fi
    IFS= read -r filter || break
    [ "$filter" = q ] && break
    [ -z "$filter" ] && [ -n "$out" ] && break
    if open_files "$filter"; then status=0; else status=1; fi
    show_folder
    [ -z "$filter" ] && [ -n "$out" ] && break
  done
  ;;
esac
offer_delete
exit $status
