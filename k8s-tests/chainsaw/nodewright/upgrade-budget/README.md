# Upgrading one worker at a time

The test installs version 2.0.0 on both workers and then upgrades them to
2.0.1. The package needs a service restart and the interruption budget
allows only one worker to be unavailable at a time.

Each poll reads both workers together. A worker counts as busy if it is
cordoned or its status is `in_progress`. The test fails if both workers
are busy at once or if the second stops waiting while the first is busy.
It checks that both workers were cordoned during the upgrade and that
both finished on the new version.
