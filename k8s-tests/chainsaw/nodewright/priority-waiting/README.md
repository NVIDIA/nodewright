# Waiting for a higher priority

A DeploymentPolicy lets `priority-middle` run on one worker at a time.
The test orders the workers by creation time and breaks ties by name,
just as the policy does. It puts a taint on the first worker so that
`priority-first` cannot run there.

`priority-middle` tolerates the taint but still has to wait for
`priority-first` on that worker. Its only slot stays available for the
second worker, which finishes while the first worker waits.

`priority-last` selects only the second worker. Even though that worker is
ready, `priority-middle` uses `sequencing: all`, so the last rollout must keep
`nodePriority` empty until the first worker catches up. The test removes the
taint and checks that the last rollout waits for both workers and then finishes.
