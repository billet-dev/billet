#!/usr/bin/env bash
. "$here/retirement-role-common.sh"
for scenario in network migration; do
  r_role_pair "$scenario"
done
