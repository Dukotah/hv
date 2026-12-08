#!/usr/bin/env bash
# Regenerate docs/img/console.svg and docs/img/grid.svg from the real hv binary.
#
# Everything runs inside a private user+PID+mount namespace, so the Console sees
# only the demo agents started here (never the real agents on this machine),
# HOME is a scratch /home/dev, and the daemon is a separate HV_INSTANCE. The
# fake claude/codex/gemini come from ./fakeagent. Linux only (WSL is fine).
#
#   scripts/screenshot/run.sh
set -euo pipefail

if [[ "${1:-}" != "--inside" ]]; then
	repo=$(cd "$(dirname "$0")/../.." && pwd)
	go=${GO:-$(command -v go || echo /usr/local/go/bin/go)}
	work=$(mktemp -d /tmp/hvshot.XXXXXX)
	trap 'rm -rf "$work"' EXIT
	mkdir -p "$work/bin" "$work/fake" "$work/out"
	(cd "$repo" && "$go" build -o "$work/bin/hv" ./cmd/hv &&
		"$go" build -o "$work/bin/screenshot" ./scripts/screenshot &&
		"$go" build -o "$work/fake/claude" ./scripts/screenshot/fakeagent)
	cp "$work/fake/claude" "$work/fake/codex"
	cp "$work/fake/claude" "$work/fake/gemini"
	unshare --user --map-root-user --pid --fork --mount-proc --mount \
		bash "$repo/scripts/screenshot/run.sh" --inside "$work"
	mkdir -p "$repo/docs/img"
	cp "$work/out/"*.svg "$repo/docs/img/"
	cat "$work/out/"*.txt "$work/out/states.json"

	exit 0
fi

work=$2
mount -t tmpfs tmpfs /home
export HOME=/home/dev USER=dev LOGNAME=dev
export PATH="$work/fake:$work/bin:/usr/bin:/bin"
export HV_INSTANCE=shot HV_CONFIG=$HOME/.config/hv/config.json HV_HOOK_STATE_DIR=$HOME/.cache/hv/agents
export XDG_RUNTIME_DIR=$work/run TMPDIR=$work/tmp XDG_CACHE_HOME=$HOME/.cache XDG_CONFIG_HOME=$HOME/.config
unset HV_COMMAND HV_PROJECTS HV_AGENT
mkdir -p "$XDG_RUNTIME_DIR" "$TMPDIR" "$HOME/.config/hv" "$HOME/projects"
chmod 700 "$XDG_RUNTIME_DIR"
cat >"$HV_CONFIG" <<EOF
{"project_roots": ["$HOME/projects"], "agent": "claude"}
EOF
cd "$HOME"
for a in claude codex gemini; do [[ $(command -v $a) == "$work/fake/$a" ]] || { echo "$a is not the fake"; exit 1; }; done

# name:agent, in start order (so the waiting one is not simply the first row).
# fakeagent picks each one's state from the folder name.
for s in api:codex web:claude docs:gemini mobile:claude infra:codex search:codex billing:claude; do
	p=${s%%:*} a=${s##*:}
	mkdir -p "projects/$p" && git -C "projects/$p" init -q
	hv new -d -name "$p" -dir ~/projects/"$p" -agent "$a" -cols 100 -rows 30 >/dev/null
	sleep 0.7
done
sleep 4
hv -once -json >"$work/out/states.json" || true

out=$work/out
screenshot -cols ${CONSOLE_COLS:-120} -rows 28 -until "WAITING" -settle 3s -o "$out/console.svg" -txt "$out/console.txt" -- hv
# The grid with five agents: seven tiles at 100x28 are too small to read.
hv kill search mobile >/dev/null
screenshot -cols 100 -rows 28 -until "WAITING" -keys a -settle 3s -o "$out/grid.svg" -txt "$out/grid.txt" -- hv

hv kill-daemon -f >/dev/null 2>&1 || true
