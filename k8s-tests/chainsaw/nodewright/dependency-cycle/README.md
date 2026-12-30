# Package dependency cycles

The lifecycle pool runs without admission webhooks, so it can create a cycle
like one admitted before dependency validation was enabled.

1. Check that the operator reports the path from `pkg-a` to `pkg-b` and back
   in the `DependencyGraphInvalid` condition. The lower-priority NodeWright
   on the same node waits, and neither NodeWright starts a Job.
2. Remove the dependency from `pkg-b` to `pkg-a`. The condition clears and
   both NodeWrights complete.
3. Restore the cycle after installation and request deletion. The finalizer
   keeps the installed packages pending. Repair the graph during deletion,
   then check that an uninstall Job starts and the NodeWright disappears.
