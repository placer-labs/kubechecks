#!/usr/bin/env bash
DIR=$1

echo "#######################"
echo " helm-unittest.sh ${DIR}"
echo "#######################"

# Runs under the Helm pinned in .tool-versions, with the helm-unittest plugin
# installed by the helm ci workflow.
helm unittest "${1}"