#!/usr/bin/env bash
# What reach aws-ssm needs on the runner (#2359), each at the version aws-ssm.pins names:
# boto3 and botocore in the action's venv, the amazon.aws collection beside ansible.posix,
# and AWS's Session Manager plugin, which the aws_ssm connection runs for every session.
#
# THE PLUGIN IS NEVER JUST DOWNLOADED. Its Debian package for this runner's architecture
# is fetched from its versioned path, and kept only when gpg, in a keyring of this run's
# holding AWS's published signer key alone, answers VALIDSIG with the pinned fingerprint
# for its detached signature, and its sha256 is the pinned digest. It is unpacked, not
# installed: no root, no maintainer script, nothing outside RUNNER_TEMP, and its
# directory goes on GITHUB_PATH. The unpacked binary must then answer the pinned version.
#
# NO CREDENTIALS. The action asks for none: the caller's own role, assumed before this
# action (aws-actions/configure-aws-credentials, OIDC), is what boto3 and the plugin use.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly runner_temp=${RUNNER_TEMP:?}
venv="$runner_temp/billet-ansible"
collections="$runner_temp/billet-collections"

# --- the pins --------------------------------------------------------------------
# EVERY LINE A PIN OR A COMMENT, each name once, before any is read; then pin NAME answers.
pins="$here/aws-ssm.pins"
n=0
seen=" "
while IFS= read -r line || [[ -n $line ]]; do
  n=$((n + 1))
  [[ -z $line || $line == \#* ]] && continue
  if [[ ! $line =~ ^([a-z0-9_]+)=([A-Za-z0-9.]+)$ ]]; then
    echo "::error::aws-ssm.pins line $n is not name=value"
    exit 1
  fi
  case "${BASH_REMATCH[1]}" in
    amazon_aws | boto3 | botocore | session_manager_plugin | session_manager_plugin_signer | \
      session_manager_plugin_sha256_amd64 | session_manager_plugin_sha256_arm64) ;;
    *)
      echo "::error::aws-ssm.pins line $n names ${BASH_REMATCH[1]}, which is not a pin this installer reads"
      exit 1
      ;;
  esac
  if [[ $seen == *" ${BASH_REMATCH[1]} "* ]]; then
    echo "::error::aws-ssm.pins names ${BASH_REMATCH[1]} twice"
    exit 1
  fi
  seen="$seen${BASH_REMATCH[1]} "
done <"$pins"
pin() { awk -F= -v name="$1" '$1 == name { print $2 }' "$pins"; }
for name in amazon_aws boto3 botocore session_manager_plugin session_manager_plugin_signer \
  session_manager_plugin_sha256_amd64 session_manager_plugin_sha256_arm64; do
  [[ -n $(pin "$name") ]] || { echo "::error::aws-ssm.pins names no $name"; exit 1; }
done
amazon_aws=$(pin amazon_aws)
boto3=$(pin boto3)
botocore=$(pin botocore)
plugin_version=$(pin session_manager_plugin)
signer=$(pin session_manager_plugin_signer)
readonly amazon_aws boto3 botocore plugin_version signer

case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 dir=ubuntu_64bit ;;
  aarch64 | arm64) arch=arm64 dir=ubuntu_arm64 ;;
  *)
    echo "::error::reach aws-ssm installs AWS's Session Manager plugin for amd64 or arm64 Linux, and this runner is $(uname -m)"
    exit 1
    ;;
esac
for tool in curl gpg dpkg-deb; do
  command -v "$tool" >/dev/null || { echo "::error::$tool is not on this runner; reach aws-ssm needs it to fetch and verify the Session Manager plugin"; exit 1; }
done
[[ -x $venv/bin/python ]] || { echo "::error::the action's venv is missing; install-ansible.sh runs first"; exit 1; }

# --- boto3 and botocore, into the venv ansible-playbook runs from -----------------
"$venv/bin/python" -m pip install --disable-pip-version-check --quiet \
  "boto3==$boto3" "botocore==$botocore"

# --- amazon.aws, beside ansible.posix, with the same retries -------------------------
attempt=1
until "$venv/bin/ansible-galaxy" collection install --collections-path "$collections" "amazon.aws:$amazon_aws"; do
  if [[ $attempt -ge 5 ]]; then
    echo "::error::installing amazon.aws $amazon_aws from Galaxy failed ${attempt} times; nothing has touched a host"
    exit 1
  fi
  attempt=$((attempt + 1))
  echo "amazon.aws install failed; retrying (${attempt}/5) in 15s"
  sleep 15
done

# --- the Session Manager plugin, verified twice ----------------------------------------
stage="$runner_temp/billet-ssm-plugin-stage"
rm -rf "$stage"
mkdir -m 0700 "$stage"
base="https://s3.amazonaws.com/session-manager-downloads/plugin/$plugin_version/$dir"
for name in session-manager-plugin.deb session-manager-plugin.deb.sig; do
  if ! curl -fsSL --retry 5 --retry-all-errors --max-time 300 -o "$stage/$name" "$base/$name"; then
    echo "::error::$base/$name could not be fetched; nothing has touched a host"
    exit 1
  fi
done

export GNUPGHOME="$stage/gnupg"
mkdir -m 0700 "$GNUPGHOME"
gpg --batch --quiet --import "$here/session-manager-plugin.asc"
# THE KEY IS AWS'S, by its fingerprint, before anything it signed is believed.
fingerprints=$(gpg --batch --with-colons --list-keys | awk -F: '$1 == "fpr" { print $10 }')
if [[ $fingerprints != "$signer" ]]; then
  echo "::error::session-manager-plugin.asc is not exactly the key whose fingerprint aws-ssm.pins names; nothing was installed"
  exit 1
fi
# THE STATUS LINES, never the human text or the exit status alone: a good signature by
# the pinned key is VALIDSIG followed by that fingerprint.
status=$(gpg --batch --status-fd 1 --verify "$stage/session-manager-plugin.deb.sig" "$stage/session-manager-plugin.deb" 2>/dev/null || true)
# A GOOD SIGNATURE BY A KEY IN FORCE: GOODSIG and VALIDSIG with the pinned fingerprint,
# and none of the lines gpg writes beside VALIDSIG for an expired or revoked key or
# signature, or for a bad one.
if ! grep -q "^\[GNUPG:\] VALIDSIG $signer " <<<"$status" ||
  ! grep -q '^\[GNUPG:\] GOODSIG ' <<<"$status" ||
  grep -qE '^\[GNUPG:\] (EXPKEYSIG|REVKEYSIG|EXPSIG|BADSIG|ERRSIG) ' <<<"$status"; then
  echo "::error::the Session Manager plugin $plugin_version for $arch is not signed by AWS's key $signer; nothing was installed"
  exit 1
fi
digest=$(python3 -c 'import hashlib, sys; print(hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$stage/session-manager-plugin.deb")
want=$(pin "session_manager_plugin_sha256_$arch")
if [[ $digest != "$want" ]]; then
  echo "::error::the Session Manager plugin $plugin_version for $arch has sha256 $digest, and aws-ssm.pins names $want; nothing was installed"
  exit 1
fi

plugin="$runner_temp/billet-ssm-plugin"
rm -rf "$plugin"
dpkg-deb -x "$stage/session-manager-plugin.deb" "$plugin"
bin="$plugin/usr/local/sessionmanagerplugin/bin"
[[ -x $bin/session-manager-plugin ]] || { echo "::error::the verified package holds no usr/local/sessionmanagerplugin/bin/session-manager-plugin"; exit 1; }
said=$("$bin/session-manager-plugin" --version 2>&1 | tr -d '[:space:]')
if [[ $said != "$plugin_version" ]]; then
  echo "::error::the unpacked Session Manager plugin answers version '$said', and aws-ssm.pins names $plugin_version"
  exit 1
fi
rm -rf "$stage"
echo "$bin" >>"$GITHUB_PATH"
echo "reach aws-ssm: boto3 $boto3, amazon.aws $amazon_aws, and the Session Manager plugin $plugin_version for $arch, signed by $signer and matching its pinned digest"
