# Interrupt grouping

The first step runs `dax` and `zeb` on one worker. It follows `dax` through apply,
config, interrupt and post-interrupt. The interrupt Job requests a restart of
`containerd`, `cron` and `foobar` together. Both packages finish and the worker
is uncordoned.

The second step checks which services each worker is asked to restart.
A DeploymentPolicy puts both workers in one batch in creation order, with
ties broken by name. The second worker has already finished `pkg-b`, so it
only needs `pkg-a`.

A PodDisruptionBudget blocks the first worker's drain while the controller
merges both packages' services. The test checks that the interrupt Job on
the second worker lists only `svc-a`. It then removes the budget, checks that
the first worker's Job lists both `svc-a` and `svc-b` and waits for both to finish.
