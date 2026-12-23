#!/bin/sh
# The host role's ledger copy and recovery against a REAL billet: see
# ledger-proof.yml. The binary is the one CI built for this run when it
# names one (BILLET_LEDGER_PROOF_BINARY), else this checkout's, built here.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
repo_root=$collections_root

# Which processes have a file open is read from Linux's /proc; a Mac answers could-not-tell,
# so the refusals would be the platform's and prove nothing of the role's.
if [ "$(uname -s)" != Linux ]; then
    echo "ledger-proof: skipped on $(uname -s): it reads /proc"
    exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT INT TERM

billet=${BILLET_LEDGER_PROOF_BINARY:-}
if [ -z "$billet" ]; then
    echo "Building billet to copy the ledgers..."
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
    "$here/ledger-proof.yml"
