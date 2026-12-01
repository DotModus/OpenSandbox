# Patch branch

Base: upstream tag `release-1.3.0` (commit `8408f65f`), the stable 1.3.0
umbrella release.

## Patch carried here

**execd ends a Jupyter run when its kernel shuts down.** Since 1.2.0, execd
ends a run whose kernel dies (status `restarting` or `dead`, `KernelDied`) or
whose websocket drops (`KernelConnectionLost`), and since 1.3.0 it finalizes
a run that replied but whose `idle` was lost. One case still hangs: shutting
the kernel down while code runs in it, which is what deleting its context
does. The kernel broadcasts `shutdown_reply` and an `idle` status, both
parented to the shutdown request, and exits without the cell's
`execute_reply`. The Jupyter server keeps the websocket open, so neither of
the existing paths fires and the `idle` does not match the run's request. The
`/code` stream stayed open, sending only pings, until the client gave up.

Deleting the context is the only way a client can stop code that ignores
interrupts (a long join in native code, say) without destroying the whole
sandbox.

`shutdown_reply` now fails the run in flight through `failExecution` with
`ename` `KernelStopped` (`components/execd/pkg/jupyter/execute`). As for
`KernelDied`, an outcome the kernel already sent (the cell's own error, or
its reply) is kept, and a finalizer already waiting for the reply is
released.

What this does not cover:

- **Code that holds the GIL.** ipykernel answers a shutdown request from its
  control thread, which needs the GIL. Native code that keeps the GIL blocks
  it, so no `shutdown_reply` arrives and the kernel is killed after the
  shutdown wait; this patch does not end that run. Native code that
  releases the GIL while it works is covered.

Drop this patch when an upstream release ends a run whose kernel is shut
down before replying.

## Rules for this branch

- Do not merge or fast-forward upstream `main` into it. Re-cut it onto a
  newer pinned commit or tag instead, and say which.
