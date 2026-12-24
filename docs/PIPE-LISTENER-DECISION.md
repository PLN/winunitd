# Named-pipe listener dependency decision

Status: closed. winunitd uses the unmodified `github.com/Microsoft/go-winio
v0.6.4`. From September 6 to December 24, 2026 it carried a patched copy of
v0.6.2.

## The defect

In v0.6.2 a listener could take a close request while the connection it was
waiting for ended with another error, such as ERROR_NO_DATA from a client that
had already left. Only nil and ErrFileClosed were translated into the listener
closed error. Any other error went back to the accept loop, which carried on,
while Close waited for that loop forever. The manager's race suite found it: a
watchdog restart hung while it closed the notification pipe.

## The patched copy

There was no release with a fix, so the repository carried the complete v0.6.2
module with one change: once the listener has taken a close request, it reports
that it is closed, whatever became of the connection. The alternative was a
listener of our own, with considerably more native code to qualify.

## The upstream fix

Upstream merged [PR #388](https://github.com/microsoft/go-winio/pull/388), which
closed [issue #85](https://github.com/microsoft/go-winio/issues/85), and released
it in v0.6.3. Compared with our patch, v0.6.4:

- lets a close win from a racing connection in the same way, for every error;
- closes a channel once instead of sending on it, so the request cannot be lost
  and several callers can close at the same time;
- returns `net.ErrClosed` from Accept, the same value as before under its
  standard name. A closed connection now returns `os.ErrClosed`, and a timeout
  also matches the deadline errors of the standard library. winunitd does not
  depend on the earlier values.

`TestListenerCloseDuringConnect` in `internal/protocol` keeps the case covered
through the public API: it closes listeners while a client connects and leaves.
It hangs on the unmodified v0.6.2. The race has to be hit there, so the test
takes many rounds. The former test inside the module could force the order, and
could also check that an ordinary connection error does not close the listener;
that needs access to the internals of go-winio.
