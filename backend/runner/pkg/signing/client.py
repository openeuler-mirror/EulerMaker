#!/usr/bin/env python3
"""Build-side file signing. Credentials never enter the build container."""

import argparse
import email.utils
import fcntl
import hashlib
import http.client
import json
import os
import random
import re
import signal
import socket
import stat
import sys
import tempfile
import threading
import time
import uuid

SOCKET_PATH = "/run/ebs-signing/sign.sock"
MAX_FILE = 512 << 20
CHUNK = 64 << 10
TOTAL_TIMEOUT = 30 * 60
ATTEMPT_TIMEOUT = 12 * 60


class SigningError(Exception):
    pass


class Retry(SigningError):
    def __init__(self, code, delay=0, refreshed=False):
        super().__init__(code)
        self.delay = delay
        self.refreshed = refreshed


class Cancelled(BaseException):
    pass


def cancelled(signum, frame):
    raise Cancelled()


def timed_out(signum, frame):
    raise TimeoutError("signing deadline exceeded")


def checksum(source):
    source.seek(0)
    digest = hashlib.sha256()
    for data in iter(lambda: source.read(CHUNK), b""):
        digest.update(data)
    source.seek(0)
    return digest.hexdigest()


def fingerprint(info):
    return (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns)


def retry_after(value):
    try:
        return min(TOTAL_TIMEOUT, max(0, int(value)))
    except (ValueError, TypeError):
        try:
            return max(0, email.utils.parsedate_to_datetime(value).timestamp() - time.time())
        except (ValueError, TypeError, OverflowError):
            return 0


def response_error(response):
    data = response.read((64 << 10) + 1)
    error = {}
    if len(data) <= 64 << 10:
        try:
            decoded = json.loads(data)
            if isinstance(decoded, dict):
                error = decoded
        except (ValueError, UnicodeError):
            pass
    code = error.get("code", "SigningRequestFailed")
    # Never print arbitrary upstream response bodies or messages.
    if not isinstance(code, str) or not re.fullmatch(r"[A-Za-z0-9_]{1,80}", code):
        code = "SigningRequestFailed"
    if error.get("retryable") is False:
        raise SigningError(code)
    if response.status == 401:
        if code == "SigningTokenRefreshed" and error.get("retryable") is True:
            raise Retry(code, refreshed=True)
        raise SigningError(code)
    if response.status in (403, 404, 409):
        raise SigningError(code)
    if error.get("retryable") is True or response.status in (429, 502, 503, 504):
        raise Retry(code, retry_after(response.getheader("Retry-After")))
    raise SigningError(code)


def attempt(source, filename, metadata, original, deadline):
    remaining = min(ATTEMPT_TIMEOUT, deadline - time.monotonic())
    if remaining <= 0:
        raise SigningError("SigningRetryBudgetExceeded")
    boundary = uuid.uuid4().hex
    prefix = (
        '--' + boundary + '\r\nContent-Disposition: form-data; name="metadata"\r\n'
        'Content-Type: application/json\r\n\r\n' + json.dumps(metadata) + '\r\n'
        '--' + boundary + '\r\nContent-Disposition: form-data; name="file"; filename="payload"\r\n'
        'Content-Type: application/octet-stream\r\n\r\n'
    ).encode()
    suffix = ('\r\n--' + boundary + '--\r\n').encode()
    source.seek(0)
    conn = http.client.HTTPConnection("localhost", timeout=remaining)
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    sock.settimeout(remaining)
    conn.sock = sock
    interrupt = None
    response = None
    sender = None
    stop = threading.Event()
    send_errors = []
    temporary = None
    signal.setitimer(signal.ITIMER_REAL, remaining)
    try:
        sock.connect(SOCKET_PATH)
        # HTTPConnection may close its socket after an early Connection: close
        # response. Keep a descriptor that can still interrupt a blocked sender.
        interrupt = sock.dup()
        conn.putrequest("POST", "/sign")
        conn.putheader("Content-Type", "multipart/form-data; boundary=" + boundary)
        conn.putheader("Content-Length", str(len(prefix) + original.st_size + len(suffix)))
        conn.putheader("Connection", "close")
        conn.endheaders()

        def send():
            try:
                sock.sendall(prefix)
                left = original.st_size
                while left and not stop.is_set():
                    data = source.read(min(CHUNK, left))
                    if not data:
                        raise SigningError("SigningInputChanged")
                    sock.sendall(data)
                    left -= len(data)
                if not stop.is_set():
                    sock.sendall(suffix)
            except Exception as exc:
                send_errors.append(exc)
                try:
                    sock.shutdown(socket.SHUT_WR)
                except OSError:
                    pass

        # Read an early 401/413 while the other direction is still uploading.
        sender = threading.Thread(target=send, daemon=True)
        sender.start()
        response = conn.getresponse()
        if response.status != 200:
            stop.set()
            response_error(response)
        sender.join(timeout=max(0, deadline - time.monotonic()))
        if sender.is_alive():
            raise TimeoutError()
        if send_errors:
            raise send_errors[0]
        length = response.getheader("Content-Length", "")
        digest = response.getheader("X-Content-SHA256", "")
        if (response.getheader("Content-Type") != "application/octet-stream"
                or not re.fullmatch(r"[0-9]{1,12}", length)
                or not 0 < int(length) <= MAX_FILE
                or not re.fullmatch(r"[0-9a-f]{64}", digest)
                or response.getheader("Transfer-Encoding") is not None):
            raise SigningError("InvalidSigningResponse")
        fd, temporary = tempfile.mkstemp(prefix=".ebs-sign-", dir=os.path.dirname(filename))
        received = 0
        result = hashlib.sha256()
        with os.fdopen(fd, "wb") as output:
            while received < int(length):
                data = response.read1(min(CHUNK, int(length) - received))
                if not data:
                    raise Retry("SigningResponseTruncated")
                output.write(data)
                result.update(data)
                received += len(data)
            if result.hexdigest() != digest:
                raise SigningError("SigningResponseChecksumMismatch")
            if (fingerprint(os.fstat(source.fileno())) != fingerprint(original)
                    or fingerprint(os.stat(filename, follow_symlinks=False)) != fingerprint(original)
                    or checksum(source) != metadata["sha256"]):
                raise SigningError("SigningInputChanged")
            info = os.fstat(output.fileno())
            if (info.st_uid, info.st_gid) != (original.st_uid, original.st_gid):
                os.fchown(output.fileno(), original.st_uid, original.st_gid)
            os.fchmod(output.fileno(), stat.S_IMODE(original.st_mode))
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, filename + ".sig")
        temporary = None
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        stop.set()
        try:
            (interrupt or sock).shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        if sender is not None:
            sender.join()
        if response is not None:
            response.close()
        conn.close()
        sock.close()
        if interrupt is not None:
            interrupt.close()
        if temporary is not None:
            os.unlink(temporary)


def sign(filename, file_type, key):
    filename = os.path.abspath(filename)
    deadline = time.monotonic() + TOTAL_TIMEOUT
    fd = os.open(filename, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        original = os.fstat(source.fileno())
        if not stat.S_ISREG(original.st_mode) or not 0 < original.st_size <= MAX_FILE:
            raise SigningError("InvalidSigningInput")
        fcntl.flock(source.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        metadata = {"type": file_type, "keyName": key, "fileName": os.path.basename(filename),
                    "size": original.st_size, "sha256": checksum(source)}
        if fingerprint(os.fstat(source.fileno())) != fingerprint(original):
            raise SigningError("SigningInputChanged")
        refreshed = False
        backoff = 1
        while True:
            if fingerprint(os.fstat(source.fileno())) != fingerprint(original):
                raise SigningError("SigningInputChanged")
            try:
                attempt(source, filename, metadata, original, deadline)
                return
            except Retry as exc:
                if exc.refreshed:
                    if refreshed:
                        raise SigningError("SigningAuthenticationFailed") from None
                    refreshed = True
                delay = exc.delay
            except (TimeoutError, ConnectionError, http.client.HTTPException):
                delay = 0
            wait = max(delay, backoff + random.uniform(0, backoff / 4))
            if time.monotonic() + wait >= deadline:
                raise SigningError("SigningRetryBudgetExceeded")
            time.sleep(wait)
            backoff = min(30, backoff * 2)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--file", required=True)
    parser.add_argument("--type", required=True, choices=("efi", "kernel-module", "ima-digestlist"))
    parser.add_argument("--key-name", required=True)
    args = parser.parse_args()
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", args.key_name):
        parser.error("invalid key name")
    signal.signal(signal.SIGTERM, cancelled)
    signal.signal(signal.SIGINT, cancelled)
    signal.signal(signal.SIGALRM, timed_out)
    try:
        sign(args.file, args.type, args.key_name)
    except Cancelled:
        print("file signing cancelled", file=sys.stderr)
        return 1
    except SigningError as exc:
        print("file signing failed: " + str(exc), file=sys.stderr)
        return 1
    except (OSError, ValueError):
        print("file signing failed: local file or connection error", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
