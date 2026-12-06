#!/bin/sh
# The host role's configuration install against a REAL billet: see
# config-install-check.yml. The binary is the one CI built for this run when it
# names one (BILLET_CONFIG_INSTALL_BINARY), else this checkout's, built here.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
repo_root=$collections_root

# The role bounds every question with coreutils' `timeout`, which a Linux host
# has and a Mac does not: skipped there rather than faked, as emitted-block-check
# is, because a case judged without the bound is not the task under test.
if ! command -v timeout >/dev/null 2>&1; then
    echo "config-install-check: skipped on $(uname -s): no timeout command, which the role's judge runs under"
    exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

billet=${BILLET_CONFIG_INSTALL_BINARY:-}
if [ -z "$billet" ]; then
    echo "Building billet to judge the renderings..."
    (cd "$repo_root" && go build -o "$work/billet" ./cmd/billet)
    billet=$work/billet
fi
# ABSOLUTE, because a case links its candidate to it from another directory.
billet=$(CDPATH= cd -- "$(dirname -- "$billet")" && pwd)/$(basename -- "$billet")

ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections" \
    PYTHONDONTWRITEBYTECODE=1 exec ansible-playbook \
    -i localhost, \
    --connection=local \
    -e "billet_gate_billet=$billet" \
    "$here/config-install-check.yml"
