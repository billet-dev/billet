#!/bin/bash -e
################################################################################
##  File:  configure-apt-sources.sh
##  Desc:  Configure apt sources with failover between Ubuntu's mirrors.
##
##  BILLET'S COPY, derived from actions/runner-images' at e75633902841. The one change:
##  the mirrors. Upstream's lists Azure's own mirror first, then the archive, which is
##  near an Azure VM and nowhere else; billet's base already names its mirrors in
##  /etc/apt/apt-mirrors.txt, and ubuntu.sources that file, in upstream's layout
##  (scripts/apt-mirrors.sh, #2423), so this keeps them and refuses a base without them.
################################################################################

grep -q 'priority:1$' /etc/apt/apt-mirrors.txt
grep -qx 'URIs: mirror+file:/etc/apt/apt-mirrors.txt' /etc/apt/sources.list.d/ubuntu.sources

# Apt changes to survive Cloud Init
cp -f /etc/apt/sources.list.d/ubuntu.sources /etc/cloud/templates/sources.list.ubuntu.deb822.tmpl
