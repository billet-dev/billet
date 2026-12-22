#!/usr/bin/env bash
# End the SSM sessions this run left open, whatever happened to it (#2417). A run that
# never rendered its hosts over SSM opened none, and nothing here fails the job: the
# reasons are in end-ssm-sessions.py.
set -u

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
targets="$RUNNER_TEMP/billet-ssm-targets"
python="$RUNNER_TEMP/billet-ansible/bin/python"

[[ -e $targets ]] || exit 0
# ITS STANDARD ERROR IS NOT SHOWN: a trace may carry an AWS message, which names the account.
if ! timeout -k 10 300 "$python" "$here/end-ssm-sessions.py" "$targets" 2>/dev/null; then
  echo "::warning::whether this run left an SSM session open could not be told: the check did not finish"
fi
exit 0
