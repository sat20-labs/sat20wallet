"""Linux test-only supervisor. FDs 3 and 4 carry control and private receipts."""

import ctypes
import errno
import json
import os
import select
import signal
import subprocess
import sys
import time


WAIT = os.WEXITED | os.WNOHANG | 0x40000000  # Linux __WALL


def become_subreaper():
    signal.signal(signal.SIGCHLD, signal.SIG_DFL)
    prctl = ctypes.CDLL(None, use_errno=True).prctl
    prctl.argtypes = [ctypes.c_int] + [ctypes.c_ulong] * 4
    prctl.restype = ctypes.c_int
    checked = ctypes.c_int()
    for option, value in ((36, 1), (37, ctypes.addressof(checked))):
        if prctl(option, value, 0, 0, 0) != 0:
            number = ctypes.get_errno()
            raise OSError(number, os.strerror(number))
    if checked.value != 1:
        raise OSError(errno.EINVAL, "subreaper readback")


def signal_child(pid, signum):
    try:
        fd = os.pidfd_open(pid)
    except ProcessLookupError:
        return
    try:
        try:
            status = os.waitid(os.P_PIDFD, fd, WAIT | os.WNOWAIT)
        except ChildProcessError as error:
            if error.errno != errno.ECHILD:
                raise
            return
        if status is None:  # Successful WNOHANG proves waitability, not exit.
            try:
                signal.pidfd_send_signal(fd, signum)
            except ProcessLookupError:
                return False
            return True
        return False
    finally:
        os.close(fd)


def receipt(fd, **record):
    data = (json.dumps(record, separators=(",", ":")) + "\n").encode("ascii")
    try:
        if os.write(fd, data) != len(data):
            raise OSError(errno.EIO, "short supervisor receipt")
    except BrokenPipeError:
        pass  # An absent reader does not relieve this owner of cleanup.


def supervise(child, control, mode, grace):
    """Seal this owner's whole tree, including newly adopted descendants."""
    requested = False
    def request_stop(_signum, _frame):
        nonlocal requested
        requested = True
    signal.signal(signal.SIGINT, request_stop)
    signal.signal(signal.SIGTERM, request_stop)
    first = signal.SIGINT if mode == "service" else signal.SIGTERM
    to_term = grace if mode == "service" else 0
    to_kill = grace + 5 if mode == "service" else grace
    children = f"/proc/self/task/{os.getpid()}/children"
    closing = None
    sent = {}
    actual = None
    open_control = True
    while True:
        while True:
            try:
                status = os.waitid(os.P_ALL, 0, WAIT)
            except ChildProcessError as error:
                if error.errno != errno.ECHILD:
                    raise
                return actual, True
            if status is None:
                break
            sent.pop(status.si_pid, None)
            if actual is None and status.si_pid == child.pid:
                exited = status.si_code == os.CLD_EXITED
                child.returncode = status.si_status if exited else -status.si_status
                actual = (status.si_status, None) if exited else (None, signal.Signals(status.si_status).name)
        now = time.monotonic()
        if closing is None and (requested or actual is not None):
            closing = now
        if closing is not None:
            elapsed = now - closing
            if elapsed >= to_kill + 2:
                return actual, False
            phase = signal.SIGKILL if elapsed >= to_kill else signal.SIGTERM if elapsed >= to_term else first
            # Enumerate only this single-threaded supervisor's own children.
            # The list is a source of candidates, never a clearance proof.
            with open(children, encoding="ascii") as stream:
                candidates = stream.read().split()
            for name in candidates:
                pid = int(name)
                if sent.get(pid) != phase and signal_child(pid, phase):
                    sent[pid] = phase
        if open_control and select.select([control], [], [], 0.025)[0]:
            # A readable control pipe is either STOP or loss of its owner.
            os.read(control, 64)
            requested = True
            open_control = False
        elif not open_control:
            time.sleep(0.025)


def terminal(output, actual, sealed, error=None):
    code, signum = actual if actual is not None else (None, None)
    receipt(output, event="terminal", exitCode=code, signal=signum, sealed=sealed, error=error)
    return 0 if sealed else 1


def run_job(control, output, mode, grace, argv):
    try:
        child = subprocess.Popen(argv, start_new_session=mode == "stage")
    except OSError as error:
        receipt(output, event="started", pid=None)
        child_free = False
        try:
            os.waitid(os.P_ALL, 0, WAIT)
        except ChildProcessError as absent:
            if absent.errno != errno.ECHILD:
                raise
            child_free = True
        return terminal(output, None, child_free, errno.errorcode.get(error.errno, "OTHER"))
    receipt(output, event="started", pid=child.pid)
    actual, sealed = supervise(child, control, mode, grace)
    return terminal(output, actual, sealed, None if sealed and actual is not None else "exit-unconfirmed")


def run_batch(argv):
    read_ctrl, write_ctrl = os.pipe()
    read_result, write_result = os.pipe()
    command = [sys.executable, "-I", "-B", __file__, "inner", str(read_ctrl), str(write_result), *argv]
    try:
        inner = subprocess.Popen(command, pass_fds=(read_ctrl, write_result))
    finally:
        os.close(read_ctrl)
        os.close(write_result)
    receipt(4, event="started", pid=inner.pid)
    try:
        actual, sealed = supervise(inner, 3, "batch", 100)
        if not sealed or actual != (0, None):
            return terminal(4, None, False, "inner-supervisor-unconfirmed")
        # The inner helper and its descendants have returned actual waits.
        with os.fdopen(read_result, "rb", closefd=False) as stream:
            raw = stream.read(2049)
        records = raw.splitlines()
        if len(raw) > 2048 or not raw.endswith(b"\n") or len(records) != 2:
            return terminal(4, None, False, "inner-receipt-missing")
        started, result = (json.loads(record) for record in records)
        if (started.get("event") != "started" or result.get("event") != "terminal" or
                result.get("sealed") is not True or result.get("error") is not None):
            return terminal(4, None, False, "inner-receipt-invalid")
        return terminal(4, (result["exitCode"], result["signal"]), True)
    finally:
        os.close(write_ctrl)  # Outer death also delivers EOF to the inner owner.
        os.close(read_result)


def main():
    mode, *args = sys.argv[1:]
    output = int(args[1]) if mode == "inner" else 4
    try:
        if not hasattr(os, "pidfd_open") or not hasattr(os, "P_PIDFD") or not hasattr(signal, "pidfd_send_signal"):
            return terminal(output, None, False, "pidfd-unavailable")
        become_subreaper()
        if mode == "batch":
            return run_batch(args)
        if mode == "inner":
            return run_job(int(args[0]), output, "batch", 90, args[2:])
        if mode in ("stage", "service"):
            return run_job(3, output, mode, float(args[0]), args[1:])
        return terminal(output, None, False, "unknown-owner-mode")
    except OSError as error:
        return terminal(output, None, False, errno.errorcode.get(error.errno, "OTHER"))
    except (ValueError, KeyError, TypeError, AttributeError):
        return terminal(output, None, False, "invalid-owner-receipt")


if __name__ == "__main__":
    raise SystemExit(main())
