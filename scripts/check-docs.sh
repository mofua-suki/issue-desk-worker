#!/bin/sh
set -eu

MAX_AGENTS_BYTES=5120
MAX_README_BYTES=14336
MAX_TOTAL_BYTES=19456

status=0

file_bytes() {
  if [ -f "$1" ]; then
    wc -c < "$1" | tr -d '[:space:]'
  else
    printf '0\n'
  fi
}

agents_bytes=$(file_bytes AGENTS.md)
readme_bytes=$(file_bytes README.md)
total_bytes=$((agents_bytes + readme_bytes))

if [ "$agents_bytes" -gt "$MAX_AGENTS_BYTES" ]; then
  printf 'AGENTS.md のサイズ上限超過: %sB > %sB\n' "$agents_bytes" "$MAX_AGENTS_BYTES" >&2
  status=1
fi

if [ "$readme_bytes" -gt "$MAX_README_BYTES" ]; then
  printf 'README.md のサイズ上限超過: %sB > %sB\n' "$readme_bytes" "$MAX_README_BYTES" >&2
  status=1
fi

if [ "$total_bytes" -gt "$MAX_TOTAL_BYTES" ]; then
  printf 'AGENTS.md + README.md の合計サイズ上限超過: %sB > %sB\n' "$total_bytes" "$MAX_TOTAL_BYTES" >&2
  status=1
fi

if command -v git >/dev/null 2>&1 && git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  md_files=$(git -c core.quotePath=false ls-files '*.md')
else
  md_files=$(find . \( -path './.git' -o -path './.tmp' \) -prune -o -type f -name '*.md' -print | sed 's|^\./||' | sort)
fi

if [ -n "$md_files" ]; then
  if ! printf '%s\n' "$md_files" | {
    link_status=0
    while IFS= read -r md; do
      [ -n "$md" ] || continue
      [ -f "$md" ] || continue
      links=$(awk '
        function label(s) {
          gsub(/`+/, "", s)
          gsub(/^[ \t]+|[ \t]+$/, "", s)
          gsub(/[ \t]+/, " ", s)
          return tolower(s)
        }
        function destination(s) {
          return s ~ /^[ \t]*(<[^<>]+>|[^ \t<>]+)([ \t]+("([^"\\]|\\.)*"|\047([^\047\\]|\\.)*\047|\(([^()\\]|\\.)*\)))?[ \t]*$/
        }
        function inline(s,    out, depth, i, j, n, marker, tail, end, code) {
          out = ""; depth = 0
          for (i = 1; i <= length(s); i++) {
            if (substr(s, i, 1) == "`") {
              j = i
              while (substr(s, j, 1) == "`") j++
              n = j - i; marker = substr(s, i, n); tail = substr(s, j)
              end = index(tail, marker)
              if (end) {
                if (depth > 0) {
                  code = substr(tail, 1, end - 1)
                  gsub(/[][]/, " ", code)
                  out = out code
                }
                i = j + end + n - 2
                continue
              }
            }
            if (substr(s, i, 1) == "[") depth++
            if (substr(s, i, 1) == "]" && depth > 0) depth--
            out = out substr(s, i, 1)
          }
          return out
        }
        {
          line = $0
          if (pending) {
            pending = 0
            if (line !~ /^[ \t]*(```+|~~~+)/ && destination(line)) {
              if (!(pending_label in definitions)) definitions[pending_label] = line
              next
            }
          }
          if (match(line, /^[ \t]*(```+|~~~+)/)) {
            fence = substr(line, RSTART, RLENGTH)
            sub(/^[ \t]*/, "", fence)
            if (!in_fence && (substr(fence, 1, 1) != "`" || substr(line, RSTART + RLENGTH) !~ /`/)) {
              in_fence = 1
              fence_char = substr(fence, 1, 1)
              fence_len = length(fence)
              next
            } else if (substr(fence, 1, 1) == fence_char && length(fence) >= fence_len &&
                       in_fence &&
                       substr(line, RSTART + RLENGTH) ~ /^[ \t]*$/) {
              in_fence = 0
              next
            }
          }
          if (in_fence) next
          if (line !~ /^[ \t]*\[\^/ && match(line, /^[ \t]*\[[^]]+\]:[ \t]*/)) {
            definition = substr(line, RSTART, RLENGTH)
            sub(/^[ \t]*\[/, "", definition)
            sub(/\]:[ \t]*$/, "", definition)
            target = substr(line, RSTART + RLENGTH)
            key = label(definition)
            if (target ~ /^[ \t]*$/) {
              pending = 1
              pending_label = key
              next
            }
            if (destination(target)) {
              if (!(key in definitions)) definitions[key] = target
              next
            }
          }
          line = inline(line)
          lines[++count] = line
        }
        END {
          for (i = 1; i <= count; i++) {
            line = lines[i]
            # Keep bracket depth so both a nested image and its link are checked.
            depth = 0
            for (j = 1; j <= length(line); j++) {
              c = substr(line, j, 1)
              if (c == "[") depth++
              if (c == "]" && depth > 0) {
                depth--
                if (substr(line, j + 1, 1) == "(" &&
                    match(substr(line, j + 2), /^[^)]+\)/)) {
                  print substr(line, j + 2, RLENGTH - 1)
                  j += RLENGTH + 1
                }
              }
            }
            line = lines[i]
            while (match(line, /\[[^][]+\](\[[^][]*\])?/)) {
              ref = substr(line, RSTART, RLENGTH)
              rest = substr(line, RSTART + RLENGTH)
              if (rest !~ /^\(/) {
                text = ref
                sub(/^\[/, "", text)
                sub(/\].*$/, "", text)
                if (ref ~ /\]\[/) {
                  sub(/^.*\]\[/, "", ref)
                  sub(/\]$/, "", ref)
                  if (ref != "") text = ref
                }
                key = label(text)
                if (key in definitions) print definitions[key]
              }
              line = rest
            }
          }
        }
      ' "$md")
      [ -n "$links" ] || continue
      md_dir=$(dirname -- "$md")
      if ! printf '%s\n' "$links" | {
        file_status=0
        while IFS= read -r raw_target; do
          target=$(printf '%s' "$raw_target" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')
          [ -n "$target" ] || continue
          case "$target" in
            \<*\>*)
              target=${target#<}
              target=${target%%>*}
              ;;
            *)
              target=${target%%[[:space:]]*}
              ;;
          esac
          case "$target" in
            ""|\#*|\/*|mailto:*|*://*)
              continue
              ;;
          esac
          path=${target%%#*}
          path=${path%%\?*}
          [ -n "$path" ] || continue
          if [ "$md_dir" = "." ]; then
            resolved=$path
          else
            resolved="$md_dir/$path"
          fi
          if [ ! -e "$resolved" ]; then
            printf 'リンク切れ: %s -> %s (%s)\n' "$md" "$raw_target" "$resolved" >&2
            file_status=1
          fi
        done
        exit "$file_status"
      }; then
        link_status=1
      fi
    done
    exit "$link_status"
  }; then
    status=1
  fi
fi

exit "$status"
