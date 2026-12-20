#!/bin/sh
# ledger-postgres-check.yml twice: a converge, and a dry run, whose cases are its own.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
export ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections"

ansible-playbook "$here/ledger-postgres-check.yml"
ansible-playbook --check "$here/ledger-postgres-check.yml"
