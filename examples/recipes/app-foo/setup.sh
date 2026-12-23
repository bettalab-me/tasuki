#!/bin/bash
# Runs once, in a VM cloned from the base image, as the user jobs run as. What
# it leaves behind is in every VM of the pool. No secrets here: every job can
# read the image, and this script's output is in the build log.
set -euo pipefail

# This directory holds the recipe's files.
brew bundle --file=Brewfile

git lfs install
swiftlint --version
