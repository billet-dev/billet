#!/bin/bash -e
################################################################################
##  File:  configure-apt-mock.sh
##  Desc:  A temporary workaround for https://github.com/Azure/azure-linux-extensions/issues/1238.
##         Cleaned up during cleanup.sh.
##
##  BILLET'S COPY, derived from actions/runner-images' at e75633902841 (unchanged in
##  behaviour at 925185f01e3b, 2026-01-28). The one change: the wrapper it writes exits
##  with the real tool's status when the tool could not download (Failed to fetch,
##  Unable to fetch), and 0 otherwise, as upstream's does for everything. Upstream's
##  passed an apt-get whose download of powershell from packages.microsoft.com timed out
##  (2026-12-07, run 47749223283), and the next step failed on a pwsh never installed
##  (127). Only that: a wrapper that kept every status failed the template's own
##  install-ms-repos.sh, whose dist-upgrade runs before configure-apt.sh sets
##  Assume-Yes and aborts at its prompt, which upstream's has always passed (v0.67.0,
##  run 48489880978, 2026-12-10).
################################################################################

prefix=/usr/local/bin

for real_tool in /usr/bin/apt /usr/bin/apt-get /usr/bin/apt-key; do
    tool=$(basename $real_tool)
    cat >$prefix/$tool <<EOT
#!/bin/sh

i=1
while [ \$i -le 30 ];do
  err=\$(mktemp)
  $real_tool "\$@" 2>\$err
  status=\$?
  fetch_failed=false
  if grep -q -e 'Failed to fetch' -e 'Unable to fetch' \$err;then
    fetch_failed=true
  fi

  # no errors, break the loop and continue normal flow
  test -f \$err || break
  cat \$err >&2

  retry=false

  if grep -q 'Could not get lock' \$err;then
    # apt db locked needs retry
    retry=true
  elif grep -q 'Could not get lock /var/lib/apt/lists/lock' \$err;then
    # apt update did not complete (race condition), needs retry
    retry=true
  elif grep -q 'Problem renaming the file /var/cache/apt/pkgcache.bin.* to /var/cache/apt/pkgcache.bin' \$err;then
    # apt-get did not complete (race condition), needs retry
    retry=true
  elif grep -q 'Problem renaming the file /var/cache/apt/srcpkgcache.bin.* to /var/cache/apt/srcpkgcache.bin' \$err;then
    # apt update did not complete (race condition), needs retry
    retry=true
  elif grep -q 'Could not open file /var/lib/apt/lists' \$err;then
    # apt update is not completed, needs retry
    retry=true
  elif grep -q 'IPC connect call failed' \$err;then
    # the delay should help with gpg-agent not ready
    retry=true
  elif grep -q 'Temporary failure in name resolution' \$err;then
    # It looks like DNS is not updated with random generated hostname yet
    retry=true
  elif grep -q 'dpkg frontend is locked by another process' \$err;then
    # dpkg process is busy by another process
    retry=true
  fi

  rm \$err
  if [ \$retry = false ]; then
    break
  fi

  sleep 5
  echo "...retry \$i"
  i=\$((i + 1))
done
if [ \$fetch_failed = true ];then
  exit \$status
fi
EOT
    chmod +x $prefix/$tool
done
