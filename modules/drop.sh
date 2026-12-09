# drop: share files via https://drop.rded.nl (rustypaste; stacks/drop in
# deploy-containers). Prints one link per file and copies them.

usage() {
  cat <<'USAGE'
usage: drop [-e EXPIRY] [-1] [FILE...]  upload FILEs (stdin if none or -)
       drop -l                          list uploads
       drop -d LINK|NAME...             delete uploads
  -e EXPIRY  lifetime, e.g. 10min, 2h, 30d (server default: 7d)
  -1         one-shot: the link works for a single download
USAGE
}

server=${DROP_URL:-https://drop.rded.nl}
token_file=${DROP_TOKEN_FILE:-${XDG_CONFIG_HOME:-$HOME/.config}/drop/token}

mode=upload field=file expire=
while getopts e:1ldh opt; do
  case $opt in
    e) expire=$OPTARG ;;
    1) field=oneshot ;;
    l) mode=list ;;
    d) mode=delete ;;
    h) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done
shift $((OPTIND - 1))

if [[ ! -r $token_file ]]; then
  echo "drop: no token in $token_file (decrypted by home-manager)" >&2
  exit 1
fi

# The token is read by curl itself, so it never shows up in argv.
req() {
  curl --fail-with-body --silent --show-error \
    --variable "token@$token_file" \
    --expand-header 'Authorization: {{token:trim}}' "$@"
}

# pbcopy, Wayland, X11, else OSC 52 (works over SSH in Ghostty/tmux).
copy() {
  if command -v pbcopy >/dev/null; then
    pbcopy
  elif [[ -n ${WAYLAND_DISPLAY-} ]] && command -v wl-copy >/dev/null; then
    wl-copy
  elif [[ -n ${DISPLAY-} ]] && command -v xclip >/dev/null; then
    xclip -selection clipboard
  elif [[ -w /dev/tty ]]; then
    printf '\e]52;c;%s\a' "$(base64 | tr -d '\n')" >/dev/tty
  else
    return 1
  fi
}

case $mode in
  list)
    req "$server/list" | jq -r 'sort_by(.creation_date_utc)[]
      | [.creation_date_utc, (.expires_at_utc // "never"), .file_size, .file_name]
      | @tsv' | if command -v column >/dev/null; then column -t -s $'\t'; else cat; fi
    ;;
  delete)
    (($#)) || { usage >&2; exit 2; }
    for arg in "$@"; do
      req -X DELETE "$server/${arg##*/}"
    done
    ;;
  upload)
    (($#)) || set -- -
    headers=()
    [[ -n $expire ]] && headers+=(-H "expire: $expire")
    links=()
    for f in "$@"; do
      if [[ $f == - ]]; then
        form="$field=@-;filename=stdin.txt"
      elif [[ -f $f ]]; then
        # Quoted, so names with , or ; survive curl's -F parsing.
        q=${f//\\/\\\\}
        form="$field=@\"${q//\"/\\\"}\""
      else
        echo "drop: $f: not a file" >&2
        exit 1
      fi
      if ! link=$(req "${headers[@]}" -F "$form" "$server/"); then
        echo "drop: $f: ${link:-upload failed}" >&2
        exit 1
      fi
      link=${link%%[[:space:]]*}
      echo "$link"
      links+=("$link")
    done
    if [[ -t 1 ]] && printf '%s\n' "${links[@]}" | copy; then
      echo "(copied)" >&2
    fi
    ;;
esac
