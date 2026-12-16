---
title: "ISO"
description: >
  How to release a new minikube ISO
---

Major releases always get a new ISO. Minor bugfixes may or may not require it: check for changes in the `deploy/iso` folder.
To check, run `git log -- deploy/iso` from the root directory and see if there has been a commit since the most recent release.

The ISO is built by CI. The build creates a PR with the version changes.
