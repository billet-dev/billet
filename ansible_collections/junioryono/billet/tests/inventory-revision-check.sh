#!/bin/sh
# The inventory a converge applies, held against the one a host last applied (#1651):
# the role's inventory-judge.yml and inventory-record.yml, judged and recorded by a REAL
# billet built from this checkout (or the one CI built, BILLET_INVENTORY_BINARY), a
# scripted billet from before the verb, or none; see inventory-revision-check.yml.
#
# THE REAL BINARY AT ITS REAL UPGRADE ROOT, /var/lib/billet/upgrades, which billet does
# not let a caller move: the play runs as root inside a private mount namespace whose
# /var/lib is an overlay on a tmpfs, so nothing it writes reaches the host. The
# inventory is a real git checkout committed at a fixed time, so the revision the role
# reads from it is known.
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
collections_root=${here%/ansible_collections/*}
repo_root=$collections_root

if [ "$(uname -s)" != Linux ]; then
    echo "inventory-revision-check: skipped on $(uname -s): the real upgrade root needs a Linux mount namespace"
    exit 0
fi

if ! sudo -n true 2>/dev/null; then
    echo "inventory-revision-check: needs passwordless sudo for its private mount namespace" >&2
    exit 1
fi

work=$(mktemp -d)
trap 'sudo -n rm -rf "$work"' EXIT INT TERM

billet=${BILLET_INVENTORY_BINARY:-}
if [ -z "$billet" ]; then
    echo "Building billet to judge and record the inventories..."
    (cd "$repo_root" && go build -o "$work/billet" ./cmd/billet)
    billet=$work/billet
fi
billet=$(CDPATH= cd -- "$(dirname -- "$billet")" && pwd)/$(basename -- "$billet")

# A BILLET FROM BEFORE THE VERB answers as one does: the words, and nothing on stdout.
cat >"$work/older-billet" <<'EOF'
#!/bin/sh
echo 'billet: unknown converge-guard command "inventory"; try prepare, settle, hold, release, status, recover or holder' >&2
exit 1
EOF
chmod 0755 "$work/older-billet"

# THE INVENTORY'S CHECKOUT, committed at 2025-12-06T05:46:40Z (1765000000).
mkdir "$work/inventory"
cat >"$work/inventory/hosts.yml" <<'EOF'
all:
  hosts:
    localhost:
      ansible_connection: local
EOF
git -C "$work/inventory" init -q
git -C "$work/inventory" add hosts.yml
GIT_AUTHOR_NAME=gate GIT_AUTHOR_EMAIL=gate@invalid GIT_COMMITTER_NAME=gate GIT_COMMITTER_EMAIL=gate@invalid \
    GIT_AUTHOR_DATE='@1765000000 +0000' GIT_COMMITTER_DATE='@1765000000 +0000' \
    git -C "$work/inventory" commit -q -m inventory
commit=$(git -C "$work/inventory" rev-parse HEAD)
branch=$(git -C "$work/inventory" symbolic-ref --short HEAD)

# HISTORY (#1667): `next` descends from that commit (B, 1765000100), and `stale` branches
# from it too but lacks B (D, 1765000200, newer by time), and `next2` holds B2 above B. HEAD
# stays on the first branch.
commit_on() {
    branch_name=$1 when=$2 from=$3
    git -C "$work/inventory" checkout -q -b "$branch_name" "$from"
    echo "# $branch_name" >>"$work/inventory/hosts.yml"
    GIT_AUTHOR_NAME=gate GIT_AUTHOR_EMAIL=gate@invalid GIT_COMMITTER_NAME=gate GIT_COMMITTER_EMAIL=gate@invalid \
        GIT_AUTHOR_DATE="@$when +0000" GIT_COMMITTER_DATE="@$when +0000" \
        git -C "$work/inventory" commit -q -am "$branch_name"
    git -C "$work/inventory" rev-parse HEAD
}
commit_b=$(commit_on next 1765000100 "$commit")
commit_d=$(commit_on stale 1765000200 "$commit")
# B2 is B's child committed in the same second: older by history, equal by time.
commit_b2=$(commit_on next2 1765000100 "$commit_b")
git -C "$work/inventory" checkout -q "$branch"

mkdir "$work/mnt"

# ROOT'S GIT READS THE GATE'S CHECKOUT, which another account owns: a controller runs the
# play as the checkout's owner, and git refuses another's repository otherwise.
sudo -n env PATH="$PATH" HOME="$work" \
    ANSIBLE_COLLECTIONS_PATH="$collections_root:$HOME/.ansible/collections:/usr/share/ansible/collections" \
    ANSIBLE_LOCAL_TEMP="$work/tmp" PYTHONDONTWRITEBYTECODE=1 \
    GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*' \
    unshare -m --propagation private /bin/sh -eu -c '
        work=$1; billet=$2; shift 2
        mount -t tmpfs tmpfs "$work/mnt"
        mkdir "$work/mnt/vl-upper" "$work/mnt/vl-work" "$work/mnt/ub-upper" "$work/mnt/ub-work"
        mount -t overlay overlay -o "lowerdir=/var/lib,upperdir=$work/mnt/vl-upper,workdir=$work/mnt/vl-work" /var/lib
        mount -t overlay overlay -o "lowerdir=/usr/bin,upperdir=$work/mnt/ub-upper,workdir=$work/mnt/ub-work" /usr/bin
        rm -rf /var/lib/billet
        mkdir -m 0755 /var/lib/billet
        # THE MANAGED BINARY a guard records, where the package installs it.
        install -m 0755 "$billet" /usr/bin/billet
        exec ansible-playbook "$@"
    ' inventory-revision-check "$work" "$billet" \
    -i "$work/inventory/hosts.yml" \
    -e "billet_gate_billet=$billet" \
    -e "billet_gate_older=$work/older-billet" \
    -e "billet_gate_checkout=$work/inventory" \
    -e "billet_gate_commit=$commit" \
    -e "billet_gate_branch=$branch" \
    -e "billet_gate_commit_b=$commit_b" \
    -e "billet_gate_commit_d=$commit_d" \
    -e "billet_gate_commit_b2=$commit_b2" \
    "$here/inventory-revision-check.yml"
