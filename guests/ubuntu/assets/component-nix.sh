#!/usr/bin/env bash
# component-nix.sh runs inside the nixenv Docker container to evaluate
# shell.nix in /repo and pack the closure into /output/nix.sqfs.
# Expects env NIX_VERSION and mounts /nix, /repo, /output.
set -euo pipefail

: "${NIX_VERSION:?NIX_VERSION env var is required}"
OUTPUT=/output/nix.sqfs

echo "=== component-nix: setup ==="
echo "127.0.0.1 $(hostname)" >> /etc/hosts

NIX_PROFILE_MARKER=/nix/.component-nix-profile-target

restore_profile() {
    if [[ -f "$NIX_PROFILE_MARKER" ]]; then
        local target
        target=$(cat "$NIX_PROFILE_MARKER")
        if [[ -e "$target" ]]; then
            mkdir -p /home/ubuntu/.local/state/nix/profiles
            ln -sfn "$target" /home/ubuntu/.local/state/nix/profiles/profile
            ln -sfn /home/ubuntu/.local/state/nix/profiles/profile /home/ubuntu/.nix-profile
            chown -R 1234:1234 /home/ubuntu/.local /home/ubuntu/.nix-profile
            return 0
        fi
    fi
    return 1
}

save_profile() {
    readlink -f /home/ubuntu/.nix-profile > "$NIX_PROFILE_MARKER"
}

if [[ "$(stat -c %u /nix)" != "1234" ]]; then
    echo "=== component-nix: fixing /nix ownership ==="
    chown -R 1234:1234 /nix
fi

if ! restore_profile; then
    echo "=== component-nix: installing nix $NIX_VERSION ==="
    sudo -u ubuntu HOME=/home/ubuntu sh -c \
        "curl -L https://releases.nixos.org/nix/nix-${NIX_VERSION}/install | sh -s -- --no-daemon --yes"
fi

export HOME=/home/ubuntu USER=ubuntu
source /home/ubuntu/.nix-profile/etc/profile.d/nix.sh
nix --version

echo "=== component-nix: running nix-shell ==="
sudo -u ubuntu bash <<'NIXEOF'
set -euo pipefail
source /home/ubuntu/.nix-profile/etc/profile.d/nix.sh
cd /repo
nix-shell --command "true"
mkdir -p /home/ubuntu/.nix-gcroots
nix-instantiate shell.nix --indirect --add-root /home/ubuntu/.nix-gcroots/shell
nix-store --realise /home/ubuntu/.nix-gcroots/shell --indirect --add-root /home/ubuntu/.nix-gcroots/shell-deps
NIXEOF

echo "=== component-nix: computing closure ==="
save_profile

SHELL_OUT=$(nix-store --realise /home/ubuntu/.nix-gcroots/shell)
mapfile -t CLOSURE < <(nix-store -qR "$SHELL_OUT")
mapfile -t DRV_CLOSURE < <(nix-store -qR /home/ubuntu/.nix-gcroots/shell)

EVAL_SOURCES=()
if [[ -f /repo/nix/sources.nix ]]; then
    mapfile -t EVAL_SOURCES < <(
        sudo -u ubuntu bash -c '
            source /home/ubuntu/.nix-profile/etc/profile.d/nix.sh
            cd /repo
            nix-instantiate --eval --strict -E "
                let srcs = import ./nix/sources.nix;
                    names = builtins.filter (n: n != \"__functor\") (builtins.attrNames srcs);
                in map (n: builtins.toString srcs.\${n}) names
            " | tr "\"[]," "\n" | grep "^/nix/store"
        ' || true
    )
fi

NIX_PROFILE_TARGET=$(readlink -f /home/ubuntu/.nix-profile)
mapfile -t NIX_SELF < <(nix-store -qR "$NIX_PROFILE_TARGET")

mapfile -t ALL_PATHS < <(printf '%s\n' "${CLOSURE[@]}" "${DRV_CLOSURE[@]}" "${EVAL_SOURCES[@]}" "${NIX_SELF[@]}" | grep -v '^$' | sort -u)
echo "Closure: ${#ALL_PATHS[@]} store paths"

FRESH_DB_STATE=$(mktemp -d)
nix-store --dump-db "${ALL_PATHS[@]}" | NIX_STATE_DIR="$FRESH_DB_STATE" nix-store --load-db > /dev/null
chown -R 1234:1234 "$FRESH_DB_STATE"

GCROOTS_FLAG=""
if [[ -d /home/ubuntu/.nix-gcroots ]]; then
    GCROOTS_FLAG="--gcroots=/home/ubuntu/.nix-gcroots"
fi

/output/nixtar \
    --output="$OUTPUT" \
    --nix-db="$FRESH_DB_STATE/db" \
    --profile-target="$NIX_PROFILE_TARGET" \
    $GCROOTS_FLAG \
    "${ALL_PATHS[@]}"

if [[ -n "${HOST_UID:-}" && -n "${HOST_GID:-}" ]]; then
    chown "${HOST_UID}:${HOST_GID}" "$OUTPUT"
fi

rm -rf "$FRESH_DB_STATE"
