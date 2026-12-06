#!/usr/bin/env bash
# Decrypts this vault into a new folder (default: on your Desktop). Usage: bash recover.sh [folder]
set -euo pipefail

vault="$(cd "$(dirname "$0")" && pwd)"

if ! command -v age >/dev/null 2>&1; then
  echo "This script needs the age command. Install it, then run this again:"
  echo "  brew install age          # macOS"
  echo "  sudo apt install age      # Debian/Ubuntu"
  echo "Other systems: https://github.com/FiloSottile/age#installation"
  exit 1
fi

# The index is JSON; macOS always has osascript and Linux nearly always has python3.
if command -v python3 >/dev/null 2>&1; then
  parser=python3
elif command -v osascript >/dev/null 2>&1; then
  parser=osascript
else
  echo "This script needs python3 to read the vault's index. Install it, or follow RECOVERY.md."
  exit 1
fi

if [ $# -gt 0 ]; then
  out="$1"
  if [ -e "$out" ]; then
    echo "\"$out\" already exists. Name a folder that doesn't exist yet."
    exit 1
  fi
else
  parent="$HOME/Desktop"
  [ -d "$parent" ] || parent="$HOME"
  base="$parent/$(basename "$vault") (decrypted)"
  out="$base"
  n=2
  while [ -e "$out" ]; do
    out="$base $n"
    n=$((n + 1))
  done
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

echo "Enter the vault password. If that fails, you'll be asked for the recovery code."
if ! age -d -o "$work/key" "$vault/vault.key.age"; then
  rm -f "$work/key"
  echo
  echo "That didn't open it. Enter the recovery code instead."
  if ! age -d -o "$work/key" "$vault/vault.recovery.age"; then
    echo "Neither the password nor the recovery code opened this vault."
    exit 1
  fi
fi

if [ -f "$vault/index.age" ]; then
  age -d -i "$work/key" -o "$work/index.json" "$vault/index.age"
else
  echo '{"files":{},"dirs":{}}' >"$work/index.json"
  echo "index.age is missing, so filenames are lost. See \"If the index is lost\" in RECOVERY.md."
fi

# NUL-separated (kind, id, dir, name) so no filename breaks the loop; unsafe paths are dropped.
case "$parser" in
python3)
  python3 - "$work/index.json" "$work/list" <<'PY'
import json, re, sys

def clean_dir(d):
    parts = [p for p in (d or "/").split("/") if p]
    return None if any(p in (".", "..") for p in parts) else "/".join(parts)

with open(sys.argv[1], encoding="utf-8") as f:
    index = json.load(f)
records = []
for d in index.get("dirs") or {}:
    c = clean_dir(d)
    if c is not None:
        records += ["D", "", c, ""]
for blob, meta in (index.get("files") or {}).items():
    c, name = clean_dir(meta.get("dir")), meta.get("name") or ""
    if c is None or name in ("", ".", "..") or "/" in name or not re.fullmatch(r"[0-9A-Za-z]+", blob):
        print("Skipped an entry with an unsafe name: %r" % name, file=sys.stderr)
        continue
    records += ["F", blob, c, name]
with open(sys.argv[2], "wb") as f:
    f.write(b"".join(r.encode("utf-8", "surrogatepass") + b"\0" for r in records))
PY
  ;;
osascript)
  cat >"$work/parse.js" <<'JS'
ObjC.import("Foundation")
function run(argv) {
  const text = $.NSString.stringWithContentsOfFileEncodingError(argv[0], $.NSUTF8StringEncoding, null).js
  const index = JSON.parse(text)
  const cleanDir = (d) => {
    const parts = (d || "/").split("/").filter(Boolean)
    return parts.some((p) => p === "." || p === "..") ? null : parts.join("/")
  }
  const records = []
  for (const d of Object.keys(index.dirs || {})) {
    const c = cleanDir(d)
    if (c !== null) records.push("D", "", c, "")
  }
  for (const [blob, meta] of Object.entries(index.files || {})) {
    const c = cleanDir(meta.dir)
    const name = meta.name || ""
    if (c === null || ["", ".", ".."].includes(name) || name.includes("/") || !/^[0-9A-Za-z]+$/.test(blob)) continue
    records.push("F", blob, c, name)
  }
  const out = records.map((r) => r + "\0").join("")
  $(out).writeToFileAtomicallyEncodingError(argv[1], true, $.NSUTF8StringEncoding, null)
}
JS
  osascript -l JavaScript "$work/parse.js" "$work/index.json" "$work/list" >/dev/null
  ;;
esac

mkdir -p "$out"
done_count=0
failed=0
while IFS= read -r -d '' kind && IFS= read -r -d '' blob &&
  IFS= read -r -d '' dir && IFS= read -r -d '' name; do
  target="$out${dir:+/$dir}"
  mkdir -p "$target"
  [ "$kind" = F ] || continue
  echo "  ${dir:+$dir/}$name"
  if [ ! -f "$vault/$blob" ]; then
    echo "    missing from the vault folder ($blob)"
    failed=$((failed + 1))
  elif age -d -i "$work/key" -o "$target/$name" "$vault/$blob" </dev/null; then
    done_count=$((done_count + 1))
  else
    failed=$((failed + 1))
  fi
done <"$work/list"

echo
echo "Decrypted $done_count file(s) into:"
echo "  $out"
if [ "$failed" -gt 0 ]; then
  echo "$failed file(s) could not be decrypted; see the messages above."
fi

if command -v open >/dev/null 2>&1 && [ "$(uname)" = Darwin ]; then
  open "$out" || true
elif command -v xdg-open >/dev/null 2>&1; then
  xdg-open "$out" >/dev/null 2>&1 || true
fi
