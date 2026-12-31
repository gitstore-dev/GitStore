#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

"""Private native test-host deployment; no shared Compose resources or image pulls."""

import argparse
import contextlib
import copy
import copy
import fcntl
import hashlib
import http.server
import importlib.util
import json
import os
from pathlib import Path
import re
import secrets
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import time
import tomllib
import urllib.error
import urllib.request
import uuid


REPO = Path(__file__).resolve().parent.parent
LABEL = "dev.gitstore.isolated-owner"
INTENT_LABEL = "dev.gitstore.isolated-create"
CONFIG_LABEL = "dev.gitstore.isolated-create-config"
VERSION = 1


class Refused(RuntimeError):
    pass


class ProcessCommandLineUnavailable(Refused):
    pass


class AmbiguousCreation(Refused):
    pass


class MissingCachedImage(Refused):
    def __init__(self, reference):
        super().__init__("required cached image missing: " + reference + "; no pull attempted; preserve its receipt")


class GoDependencyError(Refused):
    pass


class CargoDependencyError(Refused):
    pass


def permission_denied(output):
    return any(reason in output.lower() for reason in
               (b"permission denied", b"access denied", b"not authorized", b"authorization denied"))


def missing_cargo_dependency(output, pins):
    if len(output) > 2 << 20:
        return None
    name = rb"[A-Za-z0-9_-]{1,64}"
    version = rb"[0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}(?:-[A-Za-z0-9.-]{1,64})?(?:\+[A-Za-z0-9.-]{1,64})?"
    lines = output.strip().splitlines()
    if not lines or not re.fullmatch(
            rb"The command '[^\r\n]{0,8192}cargo build --release --offline --locked"
            rb"[^\r\n]{0,8192}' returned a non-zero code: 101", lines[-1]):
        return None
    if any(line.startswith((b"Error response from daemon:", b"Error:", b"Cannot connect to the Docker daemon",
                            b"error during connect:")) for line in lines):
        return None
    locked = {(pin["name"], pin["version"]) for pin in pins}
    if any(not re.fullmatch(name, n.encode()) or not re.fullmatch(version, v.encode()) for n, v in locked):
        return None
    candidates = set()
    errors = [line for line in lines if line.startswith(b"error:")]
    download = rb"error: failed to download `(" + name + rb") v(" + version + rb")`"
    absent = rb"error: no matching package named `(" + name + rb")` found"
    if not errors or any(not re.fullmatch(download, line) and not re.fullmatch(absent, line) for line in errors):
        return None
    if re.search(rb"(?m)^  attempting to make an HTTP request, but --offline was specified\r?$", output):
        for match in re.finditer(rb"(?m)^error: failed to download `(" + name + rb") v(" + version + rb")`\r?$", output):
            candidate = tuple(part.decode("ascii") for part in match.groups())
            if candidate not in locked:
                return None
            candidates.add(candidate)
    if re.search(rb"(?m)^location searched: crates.io index\r?$", output):
        for match in re.finditer(rb"(?m)^error: no matching package named `(" + name + rb")` found\r?$", output):
            matches = {pin for pin in locked if pin[0] == match[1].decode("ascii")}
            if len(matches) != 1:
                return None
            candidates.update(matches)
    return next(iter(candidates)) if len(candidates) == 1 else None


def command(args, *, env=None, data=None, timeout=60, cwd=None, cargo_pins=None):
    input_arguments = {"stdin": data} if hasattr(data, "fileno") else {"input": data}
    result = subprocess.run(args, **input_arguments, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, env=env, timeout=timeout, cwd=cwd)
    if result.returncode:
        if permission_denied(result.stderr) or permission_denied(result.stdout):
            raise PermissionError("child command permission denied")
        if (Path(str(args[0])).name == "docker" and list(args[-3:-1]) == ["image", "inspect"]
                and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.:/-]*(?:@sha256:[0-9a-f]{64})?", str(args[-1]))):
            reference = str(args[-1])
            if result.stderr.strip() in (
                    ("Error response from daemon: No such image: " + reference).encode(),
                    ("Error: No such image: " + reference).encode()):
                raise MissingCachedImage(reference)
        if (cargo_pins and Path(str(args[0])).name == "docker" and "build" in args and args[-1] == "-"
                and "--network=none" in args and "--pull=false" in args
                and env is not None and env.get("DOCKER_BUILDKIT") == "0"):
            missing = missing_cargo_dependency(result.stdout + b"\n" + result.stderr, cargo_pins)
            if missing:
                raise CargoDependencyError("required offline Cargo crate missing: " + "@".join(missing))
        # Child output can include credentials or request bodies.
        raise Refused("command failed: " + Path(str(args[0])).name)
    return result.stdout


def digest(path):
    with Path(path).open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def private_write(path, value):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, "wb" if isinstance(value, bytes) else "w") as stream:
        stream.write(value)


def checked_root(path):
    path = Path(os.path.abspath(path))
    if path.parent != REPO / ".gitstore":
        raise Refused("deployment directory must be a direct child of this worktree's .gitstore")
    for parent in (path, *path.parents):
        if parent.is_symlink():
            raise Refused("symlink in deployment directory")
        if parent == REPO:
            break
    if path == REPO / ".gitstore":
        raise Refused("the shared scratch parent is not a deployment")
    return path


def save(root, record):
    temporary = root / ("receipt-" + uuid.uuid4().hex + ".json")
    private_write(temporary, json.dumps(record, sort_keys=True, indent=2))
    descriptor = os.open(temporary, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)
    os.replace(temporary, root / "ownership.json")
    descriptor = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def load(root):
    checked_root(root)
    info = root.stat()
    receipt = root / "ownership.json"
    marker = root / "owner"
    for path in (receipt, marker):
        if path.is_symlink() or not path.is_file():
            raise Refused("missing or unsafe ownership record")
        if path.stat().st_uid != os.getuid() or path.stat().st_mode & 0o077:
            raise Refused("ownership record must be private and user-owned")
        if not 0 < path.stat().st_size <= 1_048_576:
            raise Refused("ownership record exceeds its bound")
    record = json.loads(receipt.read_text())
    if not isinstance(record["processes"], list) or len(record["processes"]) > 4:
        raise Refused("unexpected process topology in ownership record")
    if (record["schemaVersion"] != VERSION or record["root"] != str(root)
            or record["device"] != info.st_dev or record["inode"] != info.st_ino
            or record["uid"] != os.getuid() or info.st_uid != os.getuid()
            or info.st_mode & 0o077 or marker.read_text() != record["owner"]
            or not re.fullmatch(r"[0-9a-f]{32}", record["owner"])
            or record["name"] != "gitstore-isolated-" + record["owner"]):
        raise Refused("deployment ownership does not match")
    return record


@contextlib.contextmanager
def locked(root):
    checked_root(root)
    descriptor = os.open(root / "lock", os.O_RDWR | os.O_NOFOLLOW)
    try:
        fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield load(root)
    except BlockingIOError as error:
        raise Refused("another lifecycle action owns this deployment") from error
    finally:
        os.close(descriptor)


def daemon_configuration(host, identifier):
    if (not isinstance(host, str) or not re.fullmatch(r"unix://(/[A-Za-z0-9_./ @+-]+\.sock)", host)
            or ".." in Path(host[7:]).parts or not isinstance(identifier, str)
            or not re.fullmatch(r"[A-Za-z0-9:_-]{1,128}", identifier)):
        raise Refused("explicit local Docker socket and verified server ID required")
    return {"host": host, "id": identifier}


def socket_identity(endpoint):
    info = endpoint.stat()
    if not stat.S_ISSOCK(info.st_mode) or info.st_uid not in (0, os.getuid()):
        raise Refused("Docker endpoint is not an owned local socket")
    return info.st_dev, info.st_ino


def pin_daemon(root, record):
    endpoint = Path(record["daemon"]["host"][7:]).resolve(strict=True)
    identity = socket_identity(endpoint)
    descriptor = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(descriptor)
        if ((info.st_dev, info.st_ino, info.st_uid) != (record["device"], record["inode"], os.getuid())
                or info.st_mode & 0o077):
            raise Refused("Docker pin requires the exclusively owned private fixture directory")
        # A persistent hard link pins the Unix socket inode, not its replaceable
        # public pathname. Never repin or fall back after daemon replacement.
        os.link(endpoint, "daemon.sock", dst_dir_fd=descriptor, follow_symlinks=False)
        pinned = os.stat("daemon.sock", dir_fd=descriptor, follow_symlinks=False)
        if not stat.S_ISSOCK(pinned.st_mode) or (pinned.st_dev, pinned.st_ino) != identity:
            raise Refused("Docker socket changed while pinning; retain the unverified fixture")
        record["daemonPin"] = {"name": "daemon.sock", "device": pinned.st_dev, "inode": pinned.st_ino}
        save(root, record)
    finally:
        os.close(descriptor)


def pinned_socket_identity(root, record):
    pin = record.get("daemonPin", {})
    if not isinstance(pin, dict) or pin.get("name") != "daemon.sock":
        raise Refused("Docker endpoint has no persistent verified socket pin")
    descriptor = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        directory = os.fstat(descriptor)
        if ((directory.st_dev, directory.st_ino, directory.st_uid) !=
                (record["device"], record["inode"], os.getuid()) or directory.st_mode & 0o077):
            raise Refused("Docker pin directory ownership changed")
        info = os.stat(pin["name"], dir_fd=descriptor, follow_symlinks=False)
        if (not stat.S_ISSOCK(info.st_mode) or info.st_uid not in (0, os.getuid())
                or (info.st_dev, info.st_ino) != (pin.get("device"), pin.get("inode"))):
            raise Refused("persistent Docker socket pin changed")
        return info.st_dev, info.st_ino
    finally:
        os.close(descriptor)


def deadline_timeout(deadline, maximum):
    if deadline is None:
        return maximum
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise Refused("Docker operation deadline exceeded; retain all resources")
    return min(maximum, remaining)


def docker(root, *args, data=None, offline_build=False, cargo_pins=None, deadline=None):
    if cargo_pins is not None and (not offline_build or not args or args[0] != "build"):
        raise Refused("Cargo diagnostics require the isolated offline build")
    # Do not load an operator's registry credentials or implicit Compose environment.
    record = load(root)
    daemon = record.get("daemon", {})
    if not isinstance(daemon, dict):
        raise Refused("invalid Docker daemon receipt")
    daemon = daemon_configuration(daemon.get("host"), daemon.get("id"))
    identity = pinned_socket_identity(root, record)
    env = environment(root)
    # Relative addressing avoids macOS Unix socket path-length limits. Both CLI
    # invocations reconnect only through the private, lifetime-pinned inode.
    prefix = ["docker", "--config", str(root / "docker"), "--host", "unix://daemon.sock"]
    try:
        observed = command([*prefix, "info", "--format", "{{.ID}}"], env=env,
                           timeout=deadline_timeout(deadline, 10), cwd=root).decode().strip()
    except subprocess.TimeoutExpired:
        if deadline is None:
            raise
        raise Refused("Docker operation timed out; retain all resources") from None
    deadline_timeout(deadline, 60)
    if observed != daemon["id"] or identity != pinned_socket_identity(root, record):
        raise Refused("Docker daemon identity or socket changed")
    if offline_build:
        # The classic daemon builder accepts cached image IDs without resolving
        # a registry or downloading a BuildKit Dockerfile frontend.
        env["DOCKER_BUILDKIT"] = "0"
    try:
        result = command([*prefix, *args], env=env, data=data,
                         timeout=deadline_timeout(deadline, 1800 if offline_build else 60), cwd=root,
                         **({"cargo_pins": cargo_pins} if cargo_pins is not None else {}))
    except subprocess.TimeoutExpired:
        if deadline is None:
            raise
        raise Refused("Docker operation timed out; retain all resources") from None
    deadline_timeout(deadline, 60)
    return result


def container_owned(record, inspect):
    if len(inspect) != 1:
        return False
    item = inspect[0]
    mounts = item.get("Mounts", [])
    if len(mounts) != 1:
        return False
    mount = mounts[0]
    if record.get("mode") == "linux-runner":
        storage_owned = (mount.get("Type") == "volume" and bool(record.get("volume"))
                         and mount.get("Name") == record["volume"])
    else:
        storage_owned = (mount.get("Type") == "bind"
                         and mount.get("Source") == str(Path(record["root"]) / "scylla"))
    networks = {network.get("NetworkID") for network in
                item.get("NetworkSettings", {}).get("Networks", {}).values()
                if network.get("NetworkID")}
    ports = item.get("NetworkSettings", {}).get("Ports")
    if record.get("mode") == "linux-runner" and (
            item.get("HostConfig", {}).get("PortBindings") not in (None, {})
            or not (ports is None or isinstance(ports, dict) and all(value is None for value in ports.values()))):
        return False
    return (item["Id"] == record["container"]
            and item["Name"] == "/" + record["name"]
            and item["Config"]["Labels"].get(LABEL) == record["owner"]
            and intent_matches(record, "container", item["Config"]["Labels"])
            and item["Config"]["Image"] == record["image"]
            and item.get("HostConfig", {}).get("NetworkMode") == record["network"]
            and networks <= {record["network"]}
            and (not item.get("State", {}).get("Running") or networks == {record["network"]})
            and storage_owned and mount.get("Destination") == "/var/lib/scylla"
            and (not record.get("creationIntents", {}).get("container") or (
                item.get("Image") == record["image"] and item["Config"].get("User") == "0:0"
                and (item["Config"].get("Cmd") or []) == record["creationIntents"]["container"]["command"]
                and not item.get("HostConfig", {}).get("Privileged")
                and not item.get("HostConfig", {}).get("PortBindings")
                and mount.get("RW") is True)))


def network_owned(record, inspected):
    if len(inspected) != 1:
        return False
    network = inspected[0]
    expected = {identifier for identifier in (record["container"], record.get("runner")) if identifier}
    return (network["Id"] == record["network"]
            and network["Name"] == record["name"] + "-database"
            and network.get("Labels", {}).get(LABEL) == record["owner"]
            and intent_matches(record, "network", network.get("Labels", {}))
            and network.get("Driver") == "bridge" and network.get("Internal") is True
            and set(network.get("Containers", {})) <= expected)


def inspect_network(root, record):
    if not isinstance(record["network"], str) or not re.fullmatch(r"[0-9a-f]{64}", record["network"]):
        raise Refused("network receipt must contain an exact full ID")
    inspected = json.loads(docker(root, "network", "inspect", record["network"]))
    if not network_owned(record, inspected):
        raise Refused("network ownership or membership no longer matches")
    return inspected[0]


def creation_name(record, key):
    return record["name"] + {"volume": "-scylla", "network": "-database", "container": "",
                             "runner": "-runtime", "export": "-export"}[key]


def resource_ids(root, key, *, name=None, identifier=None):
    kind = key if key in ("volume", "network") else "container"
    selected_name = name if name is not None else identifier if kind == "volume" else None
    selector = ("name=^" + ("/" if kind == "container" else "") + re.escape(selected_name) + "$"
                if selected_name is not None else "id=" + identifier)
    values = docker(root, kind, "ls", *(["--all"] if kind == "container" else []),
                    *(["--no-trunc"] if kind != "volume" else []),
                    "--filter", selector, "--format", "{{.Name}}" if kind == "volume" else "{{.ID}}").decode().split()
    limit = 16 if key == "network" and name is not None else 1
    valid = (lambda value: value == selected_name) if kind == "volume" else (
        lambda value: re.fullmatch(r"[0-9a-f]{64}", value))
    if len(values) > limit or any(not valid(value) for value in values):
        raise Refused("ambiguous or incomplete Docker resource identity")
    if identifier is not None and values and values != [identifier]:
        raise Refused("Docker identity filter returned a different resource")
    return sorted(values)


def intent_matches(record, key, labels):
    intent = record.get("creationIntents", {}).get(key)
    return not intent or (labels.get(INTENT_LABEL) == intent["token"]
                          and labels.get(CONFIG_LABEL) == intent["configSHA256"])


def creation_args(record, key):
    intent = record["creationIntents"][key]
    requested = intent["requested"]
    if (not isinstance(requested, list) or not 2 <= len(requested) <= 512
            or any(not isinstance(value, str) or len(value) > 8192 or "\0" in value for value in requested)):
        raise Refused("unsafe creation intent arguments")
    fingerprint = hashlib.sha256(json.dumps(requested, separators=(",", ":")).encode()).hexdigest()
    kind = key if key in ("volume", "network") else "container"
    name = (requested[-1] if key in ("volume", "network") else
            requested[requested.index("--name") + 1] if "--name" in requested else None)
    if (intent["name"] != creation_name(record, key) or requested[:2] != [kind, "create"]
            or name != intent["name"] or fingerprint != intent["configSHA256"]
            or not re.fullmatch(r"[0-9a-f]{32}", intent["token"])
            or not any(requested[index:index + 2] == ["--label", LABEL + "=" + record["owner"]]
                       for index in range(len(requested) - 1))):
        raise Refused("creation intent identity or configuration changed")
    return [*requested[:2], "--label", INTENT_LABEL + "=" + intent["token"],
            "--label", CONFIG_LABEL + "=" + fingerprint, *requested[2:]]


def replay_creation(root, record, key):
    args = creation_args(record, key)
    try:
        identifier = docker(root, *args).decode().strip()
        if (identifier != creation_name(record, key) if key == "volume"
                else not re.fullmatch(r"[0-9a-f]{64}", identifier)):
            raise ValueError("missing complete creation response")
        return identifier
    except PermissionError:
        raise
    except (Refused, OSError, ValueError, subprocess.SubprocessError) as error:
        raise AmbiguousCreation("creation response ambiguous; retained intent requires verified cleanup") from error


def create_owned(root, record, key, args, validate):
    name = creation_name(record, key)
    if record.get(key) or record.get("creationIntents", {}).get(key):
        raise Refused("creation requires a new unused resource intent")
    if resource_ids(root, key, name=name):
        raise Refused("refusing to adopt a pre-existing deterministic name")
    image = record.get("image") if key == "container" else record.get("runnerImage")
    command_args = args[args.index(image) + 1:] if key not in ("network", "volume") else []
    intent = {"name": name, "token": uuid.uuid4().hex, "state": "pending", "requested": args,
              "configSHA256": hashlib.sha256(json.dumps(args, separators=(",", ":")).encode()).hexdigest(),
              "command": command_args}
    record.setdefault("creationIntents", {})[key] = intent
    creation_args(record, key)
    save(root, record)  # Durable intent precedes any non-idempotent Docker request.
    identifier = replay_creation(root, record, key)
    candidate = copy.deepcopy(record)
    candidate[key] = identifier
    try:
        validate(root, candidate)
    except PermissionError:
        raise
    except (Refused, OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        raise AmbiguousCreation("created resource could not be verified; retained pending intent") from error
    record[key] = identifier
    intent["state"], intent["id"] = "recorded", identifier
    save(root, record)
    return identifier


def create_network(root, record):
    name = creation_name(record, "network")
    record["state"] = "starting"
    create_owned(root, record, "network",
                 ["network", "create", "--driver", "bridge", "--internal",
                  "--label", LABEL + "=" + record["owner"], name], inspect_network)


def inspect_volume(root, record):
    name = record.get("volume")
    if name != creation_name(record, "volume") or not record.get("creationIntents", {}).get("volume"):
        raise Refused("datastore volume receipt is missing or invalid")
    creation_args(record, "volume")
    volumes = json.loads(docker(root, "volume", "inspect", name))
    if (len(volumes) != 1 or volumes[0].get("Name") != name or volumes[0].get("Driver") != "local"
            or volumes[0].get("Scope") != "local" or volumes[0].get("Options")
            or (volumes[0].get("Labels") or {}).get(LABEL) != record["owner"]
            or not intent_matches(record, "volume", volumes[0].get("Labels") or {})):
        raise Refused("datastore volume ownership changed")
    return volumes[0]


def inspect_container(root, record):
    if not isinstance(record["container"], str) or not re.fullmatch(r"[0-9a-f]{64}", record["container"]):
        raise Refused("container receipt must contain an exact full ID")
    if record.get("mode") != "linux-runner":
        storage = root / "scylla"
        info = storage.stat()
        if storage.is_symlink() or [info.st_dev, info.st_ino] != record["storage"]:
            raise Refused("datastore storage no longer matches ownership")
    inspected = json.loads(docker(root, "container", "inspect", record["container"]))
    if not container_owned(record, inspected):
        raise Refused("refusing to act on a container with mismatched ownership")
    if record.get("mode") == "linux-runner":
        inspect_volume(root, record)
    return inspected[0]


def process_stamp(pid):
    if sys.platform == "linux":
        arguments = Path(f"/proc/{pid}/cmdline").read_bytes()
        if not arguments:
            raise ProcessCommandLineUnavailable("process has no readable command line")
        return json.dumps(proc_identity(pid)) + "\0" + os.fsdecode(arguments)
    return command(["ps", "-p", str(pid), "-o", "lstart=", "-o", "command="]).decode().strip()


def proc_identity(pid):
    directory = Path(f"/proc/{pid}")
    info = directory.stat()
    fields = (directory / "stat").read_text().rsplit(")", 1)[1].split()
    boot = (Path("/proc/sys/kernel/random") / "boot_id").read_text().strip()
    uuid.UUID(boot)
    return [boot, info.st_dev, info.st_ino, int(fields[19])]


def require_pidfds():
    if (sys.platform != "linux" or not hasattr(os, "pidfd_open")
            or not hasattr(signal, "pidfd_send_signal")):
        raise Refused("native lifecycle requires Linux kernel pidfds; no numeric-PID fallback")
    try:
        descriptor = os.pidfd_open(os.getpid(), 0)
    except OSError as error:
        raise Refused("kernel pidfds are unavailable; no native startup is safe") from error
    os.close(descriptor)


def require_native_startup():
    require_pidfds()
    if signal.getsignal(signal.SIGCHLD) != signal.SIG_DFL:
        raise Refused("native startup requires the default child-reaping disposition")


@contextlib.contextmanager
def held_processes(root, record):
    if record["processes"]:
        require_pidfds()
    with contextlib.ExitStack() as stack:
        held = []
        for item in record["processes"]:
            if type(item["pid"]) is not int or item["pid"] < 2 or "procIdentity" not in item:
                raise Refused("missing strong native process identity")
            try:
                descriptor = os.pidfd_open(item["pid"], 0)
            except ProcessLookupError:
                continue
            stack.callback(os.close, descriptor)
            if select.select([descriptor], [], [], 0)[0]:
                continue
            # Identity is checked after opening the handle. Later PID reuse cannot
            # redirect a signal or exit observation away from this kernel process.
            if not process_owned(root, item):
                continue
            held.append((item, descriptor))
        yield held


def process_owned(root, item):
    if type(item["pid"]) is not int or item["pid"] < 2:
        raise Refused("process receipt must contain one positive process ID")
    try:
        os.kill(item["pid"], 0)
    except ProcessLookupError:
        return False
    executable = Path(item.get("program", root / item["executable"]))
    expected = Path(sys.executable).resolve() if item["executable"] == "python" else root / item["executable"]
    if executable != expected or item["executable"] not in ("python", "api", "git"):
        raise Refused("process executable is outside its declared test role")
    if item["executable"] == "python" and str(root / "issuer.py") not in item["stamp"]:
        raise Refused("Python process is not the owned issuer")
    if (executable.is_symlink() or digest(executable) != item["sha256"]
            or process_stamp(item["pid"]) != item["stamp"]):
        raise Refused("refusing to signal a changed or reused process")
    if sys.platform == "linux":
        if item.get("procIdentity") != proc_identity(item["pid"]):
            raise Refused("kernel process identity no longer matches")
        if Path(f"/proc/{item['pid']}/exe").resolve() != executable.resolve():
            raise Refused("running executable no longer matches ownership")
    else:
        mappings = command(["lsof", "-a", "-p", str(item["pid"]), "-d", "txt", "-Fn"]).decode()
        expected_info = executable.stat()
        mapped = False
        for line in mappings.splitlines():
            if not line.startswith("n/"):
                continue
            try:
                info = Path(line[1:]).stat()
            except OSError:
                continue
            if (info.st_dev, info.st_ino) == (expected_info.st_dev, expected_info.st_ino):
                mapped = True
                break
        if not mapped:
            raise Refused("running executable no longer matches ownership")
    return True


def reserve_ports(count):
    listeners = []
    try:
        for _ in range(count):
            listener = socket.socket()
            listeners.append(listener)
            listener.bind(("127.0.0.1", 0))
        return [listener.getsockname()[1] for listener in listeners], listeners
    except BaseException:
        for listener in listeners:
            listener.close()
        raise


def toml_value(value):
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, list):
        return "[" + ", ".join(toml_value(item) for item in value) + "]"
    if isinstance(value, dict):
        return "{ " + ", ".join(json.dumps(key) + " = " + toml_value(item)
                               for key, item in value.items()) + " }"
    return json.dumps(value)


def render_config(config):
    lines = []

    def table(value, path):
        if path:
            lines.append("[" + ".".join(json.dumps(part) for part in path) + "]")
        for key, item in value.items():
            if not isinstance(item, dict):
                lines.append(json.dumps(key) + " = " + toml_value(item))
        for key, item in value.items():
            if isinstance(item, dict):
                table(item, [*path, key])

    table(config, [])
    return "\n".join(lines) + "\n"


def configuration(root, record, ports, scylla):
    base = tomllib.loads((REPO / "config/config.toml").read_text())
    base["grpc_auth"]["hmac_secret"] = (root / "rpc-secret").read_text()
    base["git_service"]["data_dir"] = str(root / "repos")
    base["git_service"]["bind_host"] = "127.0.0.1"
    base["git_service"]["grpc_port"] = ports[0]
    base["git_service"]["catalog"]["uri"] = f"dns:///127.0.0.1:{ports[4]}"
    api = base["api"]
    api["authentication"]["simple"]["users_file"] = str(root / "users.yaml")
    api["authentication"]["simple"]["jwt"]["secret"] = (root / "jwt-secret").read_text()
    api["authentication"]["provider"]["chain"] = ["simple", "oidc", "anonymous"]
    api["authentication"]["oidc"] = {
        "issuer_uri": f"http://127.0.0.1:{ports[1]}", "audience": record["audience"],
        "client_id": "isolated-cli", "username_claim": "sub",
    }
    api["authorization"]["provider"] = "opa"
    api["authorization"]["opa"]["initial_admin_subject"] = record["admin"]
    api["authorization"]["simple"]["policy_file"] = str(root / "policy.yaml")
    api["git_service"]["uri"] = f"dns:///127.0.0.1:{ports[0]}"
    api["datastore"] = {"provider": "scylla", "scylla": {
        "hosts": [scylla], "keyspace": "gitstore_isolated_" + record["owner"],
    }}
    for role in ("admin", "smart_http", "catalog", "storefront"):
        api.setdefault(role, {})["bind_host"] = "127.0.0.1"
    api["discovery"] = {
        "enabled": True, "profile_id": record["name"], "allow_local_http": True,
        "required_features": ["discovery@1", "admin.self-access-review@1"],
        "providers": [
            {"id": "password", "kind": "simple", "display_name": "Test password",
             "login": {"method": "password", "endpoint_id": "admin", "operation": "login"}},
            {"id": "issuer", "kind": "oidc", "display_name": "Test issuer",
             "approved_hosts": ["127.0.0.1"], "profiles": [{
                 "id": "cli", "application_kind": "native", "bootstrap_method": "pre_registered",
                 "client_id": "isolated-cli", "scopes": ["openid"],
                 "token_endpoint_auth_method": "none", "flows": ["authorization_code_pkce"],
                 "callbacks": [{"kind": "loopback", "host": "127.0.0.1", "path": "/callback",
                                "dynamic_port": True}],
                 "resource_target": {"parameter": "resource", "value": record["audience"],
                                     "grants": ["authorization_code"]},
             }]},
        ],
        "endpoints": [
            {"id": "admin", "role": "admin", "protocol": "graphql-over-http",
             "authentication": {"anonymous_access": "operation_dependent", "credentials": [
                 {"provider_id": "password", "scheme": "basic", "deliveries": ["authorization_header"]},
                 {"provider_id": "password", "scheme": "bearer", "deliveries": ["authorization_header"]},
                 {"provider_id": "issuer", "scheme": "bearer", "deliveries": ["authorization_header"],
                  "client_profile_ids": ["cli"], "accepted_audiences": [record["audience"]]},
             ]}},
            {"id": "ws", "role": "admin", "protocol": "graphql-transport-ws",
             "authentication": {"anonymous_access": "operation_dependent", "credentials": [
                 {"provider_id": "password", "scheme": "bearer", "deliveries": ["connection_init_authorization"]},
             ]}},
            {"id": "git", "role": "git", "protocol": "git-smart-http",
             "authentication": {"anonymous_access": "operation_dependent", "credentials": [
                 {"provider_id": "password", "scheme": "basic", "deliveries": ["authorization_header"]},
             ]}},
        ],
    }
    configurations = []
    for offset in (2, 6):
        cfg = copy.deepcopy(base)
        cfg["api"].update(admin_port=ports[offset], git_port=ports[offset + 1],
                          grpc_port=ports[offset + 2], storefront_port=ports[offset + 3])
        cfg["api"]["advertised"]["admin"] = {
            "uri": f"http://127.0.0.1:{ports[offset]}/admin/graphql", "disclose": True,
        }
        cfg["api"]["advertised"]["git_http"] = {
            "uri": f"http://127.0.0.1:{ports[offset + 1]}/{{namespace}}/{{repository}}", "disclose": True,
        }
        configurations.append(cfg)
    return configurations


def prepare(root, artifacts):
    root = checked_root(root)
    root.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    root.mkdir(mode=0o700)  # Exclusive; never adopt a pre-existing fixture.
    info = root.stat()
    owner = uuid.uuid4().hex
    record = {"schemaVersion": VERSION, "owner": owner, "root": str(root),
              "device": info.st_dev, "inode": info.st_ino, "uid": os.getuid(),
              "name": "gitstore-isolated-" + owner, "state": "prepared",
              "admin": "admin-" + owner, "actor": "actor-" + owner,
              "namespace": "isolated-" + owner, "repository": "catalog",
              "audience": "https://isolated.example.test/" + owner, "processes": [],
              "container": None, "network": None, "artifacts": {}}
    private_write(root / "owner", owner)
    private_write(root / "lock", "")
    save(root, record)
    for directory in ("docker", "home", "scratch", "repos"):
        (root / directory).mkdir(mode=0o700)
    for role, artifact, receipt, kind in artifacts:
        source = Path(artifact).absolute()
        if source.is_symlink() or not source.is_file() or not os.access(source, os.X_OK):
            raise Refused("artifact must be an explicitly supplied executable file")
        command([sys.executable, str(REPO / "scripts/capacity-build-receipt.py"),
                 "verify", "api" if role == "cli" else role, str(source), receipt])
        proof = json.loads(Path(receipt).read_text())
        if proof["buildKind"] != "repository-" + kind:
            raise Refused("artifact has the wrong build recipe")
        target = root / role
        with source.open("rb") as source_file, target.open("xb") as target_file:
            shutil.copyfileobj(source_file, target_file)
        target.chmod(0o700)
        if digest(target) != proof["artifactSha256"]:
            raise Refused("artifact changed after source verification")
        record["artifacts"][role] = digest(target)
    for filename in ("rpc-secret", "jwt-secret", "admin-password", "actor-password"):
        private_write(root / filename, secrets.token_urlsafe(40))
    private_write(root / "policy.yaml",
                  "apiVersion: rbac.authorization.gitstore.dev/v1beta1\n"
                  "kind: RbacLocalConfiguration\ndefaultDeny: true\nclusterRoles: {}\n")
    for subject, filename in ((record["admin"], "admin-password"), (record["actor"], "actor-password")):
        command([str(root / "cli"), "gitctl", "users", "add", "--file", str(root / "users.yaml"),
                 "--username", subject, "--email", subject + "@example.test",
                 "--display-name", "Test identity", "--password-stdin"],
                data=(root / filename).read_bytes() + b"\n", env=environment(root))
    (root / "users.yaml").chmod(0o600)
    private_write(root / "issuer.py", Path(__file__).read_text())
    save(root, record)
    return record


def environment(root):
    return {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": str(root / "home"),
            "TMPDIR": str(root / "scratch"), "GOTOOLCHAIN": "local", "GOPROXY": "off",
            "GOSUMDB": "off"}


def start_process(root, record, executable, args, env, program=None, on_spawn=None):
    require_native_startup()
    program = Path(program or root / executable).resolve()
    if digest(program) != record["artifacts"][executable]:
        raise Refused("owned artifact changed before startup")
    # No deployment logs: errors are generic and no credentials are emitted.
    child = subprocess.Popen([str(program), *args], env=env, cwd=root,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                             stderr=subprocess.DEVNULL, start_new_session=True)
    try:
        if on_spawn:
            on_spawn(child)
        deadline = time.monotonic() + 1
        while True:
            try:
                stamp = process_stamp(child.pid)
                break
            except ProcessCommandLineUnavailable:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise
                time.sleep(min(0.01, remaining))
        identity = proc_identity(child.pid)
        item = {"pid": child.pid, "stamp": stamp, "executable": executable,
                "program": str(program), "sha256": record["artifacts"][executable],
                "procIdentity": identity}
        record["processes"].append(item)
        save(root, record)
    except BaseException:
        # This unreaped child is still held by its single-threaded direct parent.
        child.terminate()
        child.wait(timeout=10)
        raise
    return child


def start(root, record, image):
    if (record["state"] != "prepared" or record["container"] or record["processes"]
            or record.get("network")):
        raise Refused("deployment has already been started; never resume or adopt it")
    for role in ("api", "cli", "git"):
        artifact = root / role
        if artifact.is_symlink() or digest(artifact) != record["artifacts"][role]:
            raise Refused("owned artifact changed before deployment creation")
    require_native_startup()
    images = json.loads(docker(root, "image", "inspect", image))
    image_id = images[0]["Id"]
    if not image_id.startswith("sha256:") or len(images) != 1:
        raise Refused("expected exactly one locally available image")
    record["image"] = image_id
    (root / "scylla").mkdir(mode=0o700)
    info = (root / "scylla").stat()
    record["storage"] = [info.st_dev, info.st_ino]
    create_network(root, record)
    created = docker(root, "container", "create", "--name", record["name"],
                     "--label", LABEL + "=" + record["owner"], "--publish", "127.0.0.1::9042",
                     "--mount", f"type=bind,source={root / 'scylla'},target=/var/lib/scylla",
                     "--user", "0:0", "--network", record["network"], "--pull", "never", image_id,
                     "--developer-mode=1", "--overprovisioned=1", "--smp=1").decode().strip()
    record["container"] = created
    record["state"] = "starting"
    save(root, record)
    inspect_network(root, record)
    inspect_container(root, record)
    docker(root, "container", "start", created)
    item = inspect_container(root, record)
    published = item["NetworkSettings"]["Ports"]["9042/tcp"]
    if len(published) != 1 or published[0]["HostIp"] != "127.0.0.1":
        raise Refused("datastore binding is not exclusively loopback")
    scylla = "127.0.0.1:" + published[0]["HostPort"]
    deadline = time.monotonic() + 300
    while True:
        observed = inspect_container(root, record)
        if not observed["State"]["Running"]:
            raise Refused("owned datastore exited before readiness")
        try:
            docker(root, "container", "exec", created, "cqlsh", "127.0.0.1", "-e", "DESCRIBE CLUSTER")
            break
        except Refused:
            if time.monotonic() >= deadline:
                raise Refused("fresh datastore did not become ready; retain its ownership receipt")
            time.sleep(1)
    keyspace = "gitstore_isolated_" + record["owner"]
    docker(root, "container", "exec", created, "cqlsh", "127.0.0.1", "-e",
           "CREATE KEYSPACE " + keyspace +
           " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"
           " AND durable_writes=true")
    ports, listeners = reserve_ports(10)
    try:
        record["ports"] = ports
        configurations = configuration(root, record, ports, scylla)
        for index, cfg in enumerate(configurations):
            private_write(root / f"api-{index}.toml", render_config(cfg))
        private_write(root / "fixture.json", json.dumps({
            "issuer": f"http://127.0.0.1:{ports[1]}", "namespace": record["namespace"],
            "admin": record["admin"], "actor": record["actor"], "scylla": scylla,
            "apiA": f"http://127.0.0.1:{ports[2]}", "apiB": f"http://127.0.0.1:{ports[6]}",
            "git": f"http://127.0.0.1:{ports[3]}",
            "gaps": ["namespace/repository seeding and readiness", "trusted group",
                     "unsupported/unavailable provider phases", "proxy/private-listener isolation",
                     "non-Admin listener", "deployed qualification"],
        }))
        record["artifacts"]["python"] = digest(sys.executable)
        # The issuer reads this receipt in its child process, before start_process
        # can record that child's PID. Publish every startup input first.
        save(root, record)
        # The OS reserves every candidate until its specific process is launched.
        listeners[1].close()
        start_process(root, record, "python", [str(root / "issuer.py"), "_issuer", "--root", str(root)],
                      environment(root), program=sys.executable)
        await_endpoint(root, record["processes"][-1], ports[1], "/.well-known/openid-configuration")
        listeners[0].close()
        start_process(root, record, "git", ["--config-file", str(root / "api-0.toml")], environment(root))
        git_process = record["processes"][-1]
        for index, offset in ((0, 2), (1, 6)):
            for listener in listeners[offset:offset + 4]:
                listener.close()
            env = environment(root)
            env.update(GITSTORE_RBAC_NATIVE_TEST_CONFIG=str(root / f"api-{index}.toml"),
                       GITSTORE_RBAC_NATIVE_TEST_OWNED="1", GITSTORE_RBAC_NATIVE_TEST_SCYLLA_NAT="1")
            start_process(root, record, "api", ["-test.run=^TestRBACNativeProcess$", "-test.timeout=0"], env)
            await_endpoint(root, record["processes"][-1], ports[offset], "/ready/admin")
        await_endpoint(root, git_process, ports[0], None)
    finally:
        for listener in listeners:
            listener.close()
    write_test_environment(root, record, ports)
    inspect_network(root, record)
    if not inspect_container(root, record)["State"]["Running"]:
        raise Refused("owned datastore exited during fixture setup")
    if not all(process_owned(root, item) for item in record["processes"]):
        raise Refused("owned native process exited during fixture setup")
    if not listener_owned(root, git_process, ports[0]):
        raise Refused("owned Git listener disappeared during fixture setup")
    record["state"] = "started-unqualified"
    save(root, record)


def stop(root, record, remove=True):
    pids = [item["pid"] for item in record["processes"]]
    if len(set(pids)) != len(pids):
        raise Refused("duplicate process ownership records")
    with held_processes(root, record) as held:
        if record["network"]:
            inspect_network(root, record)
        if record["container"]:
            inspect_container(root, record)
        # Validate the entire set before the first destructive effect.
        for _, descriptor in held:
            try:
                signal.pidfd_send_signal(descriptor, signal.SIGTERM)
            except ProcessLookupError:
                pass
        deadline = time.monotonic() + 30
        for _, descriptor in held:
            if not select.select([descriptor], [], [], max(0, deadline - time.monotonic()))[0]:
                raise Refused("owned process did not exit; retaining storage and receipt")
    record["processes"] = []
    save(root, record)
    if record["container"] and remove:
        inspect_container(root, record)
        docker(root, "container", "rm", record["container"])
        record["container"] = None
        save(root, record)
    elif record["container"]:
        inspect_container(root, record)
        docker(root, "container", "stop", record["container"])
    if record["network"] and remove:
        inspect_network(root, record)
        docker(root, "network", "rm", record["network"])
        record["network"] = None
        save(root, record)
    record["state"] = "stopped"
    save(root, record)
    # Keep private files/storage; do not recursively remove paths a user may have edited.


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_):
        return None


def request(url, body=None, headers=None):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        with opener.open(urllib.request.Request(url, data=body, headers=headers or {}), timeout=5) as response:
            data = response.read(1_048_577)
            if len(data) > 1_048_576:
                raise Refused("fixture response exceeded its bound")
            return data
    except urllib.error.HTTPError as error:
        error.close()
        if error.code in (401, 403):
            raise PermissionError("owned fixture request permission denied") from error
        if 300 <= error.code < 400:
            raise Refused("refusing to redirect an owned fixture request") from error
        raise


def await_endpoint(root, item, port, path, pump=None):
    deadline = time.monotonic() + 300
    while time.monotonic() < deadline:
        if pump:
            pump()
        if not process_owned(root, item):
            raise Refused("owned process exited before readiness")
        # Prove route binding, not only a metric identity or different URL.
        if listener_owned(root, item, port):
            try:
                if path is None:
                    with socket.create_connection(("127.0.0.1", port), timeout=1):
                        pass
                else:
                    request(f"http://127.0.0.1:{port}{path}")
                if process_owned(root, item):
                    return
            except (urllib.error.URLError, TimeoutError) as error:
                if ((isinstance(error, urllib.error.HTTPError) and error.code in (401, 403))
                        or isinstance(getattr(error, "reason", None), PermissionError)):
                    raise PermissionError("owned endpoint access denied") from error
                pass
        time.sleep(0.2)
    raise Refused("owned endpoint did not become ready; no qualification is claimed")


def listener_owned(root, item, port):
    if not process_owned(root, item):
        return False
    if sys.platform == "linux":
        sockets = {}
        for descriptor in Path(f"/proc/{item['pid']}/fd").iterdir():
            try:
                target = str(descriptor.readlink())
            except FileNotFoundError:
                continue
            match = re.fullmatch(r"socket:\[(\d+)\]", target)
            if match:
                sockets[match.group(1)] = descriptor
        addresses = {"0100007F"}
        if port in item.get("publishedPorts", []):
            addresses.add("00000000")
        for line in Path(f"/proc/{item['pid']}/net/tcp").read_text().splitlines()[1:]:
            fields = line.split()
            if len(fields) < 10:
                raise Refused("malformed kernel listener table")
            address, separator, local_port = fields[1].partition(":")
            if (separator and fields[3] == "0A" and address.upper() in addresses
                    and local_port.upper() == f"{port:04X}" and fields[9] in sockets):
                try:
                    same_socket = str(sockets[fields[9]].readlink()) == f"socket:[{fields[9]}]"
                except FileNotFoundError:
                    continue
                if same_socket and process_owned(root, item):
                    return True
        return False
    observation = subprocess.run(["lsof", "-nP", "-a", "-p", str(item["pid"]), "-iTCP:" + str(port),
                                  "-sTCP:LISTEN", "-Fn"], stdout=subprocess.PIPE,
                                 stderr=subprocess.PIPE, timeout=5)
    if permission_denied(observation.stderr):
        raise PermissionError("owned listener observation denied")
    if observation.returncode not in (0, 1):
        raise Refused("cannot verify owned listener binding")
    lines = observation.stdout.decode().splitlines()
    approved = {f"n127.0.0.1:{port}"}
    if port in item.get("publishedPorts", []):
        approved |= {f"n*:{port}", f"n0.0.0.0:{port}"}
    return ({line[1:] for line in lines if line.startswith("p")} == {str(item["pid"])}
            and bool(approved.intersection(lines))
            and process_owned(root, item))


def deployment_status(root, record):
    processes = []
    git_ready = False
    for item in record["processes"]:
        try:
            live = process_owned(root, item)
            state = "live" if live else "exited"
            if live and item["executable"] == "git":
                git_ready = listener_owned(root, item, record["ports"][0])
        except PermissionError:
            raise
        except (Refused, OSError, subprocess.SubprocessError):
            state = "unverified"
        processes.append({"pid": item["pid"], "executable": item["executable"], "state": state})
    state = record["state"]
    if state == "started-unqualified" and (not git_ready or any(item["state"] != "live" for item in processes)):
        state = "not-ready"
    return {"state": state, "name": record["name"], "qualification": False,
            "processes": processes, "liveProcesses": sum(item["state"] == "live" for item in processes),
            "gitReady": git_ready}


def write_test_environment(root, record, ports):
    for kind in ("admin", "actor"):
        payload = json.dumps({
            "query": "mutation($username:String!,$password:String!){login(input:{username:$username,password:$password}){token{accessToken}}}",
            "variables": {"username": record[kind], "password": (root / (kind + "-password")).read_text()},
        }).encode()
        response = json.loads(request(f"http://127.0.0.1:{ports[2]}/admin/graphql", payload,
                                      {"Content-Type": "application/json"}))
        if response.get("errors"):
            raise Refused("fresh identity login failed")
        token = response["data"]["login"]["token"]["accessToken"]
        if not isinstance(token, str) or not token or len(token) > 32768:
            raise Refused("invalid generated identity token")
        private_write(root / (kind + "-token"), token)
    values = {
        "RBAC_TEST_API_A": f"http://127.0.0.1:{ports[2]}",
        "RBAC_TEST_API_B": f"http://127.0.0.1:{ports[6]}",
        "RBAC_TEST_GIT_URL": f"http://127.0.0.1:{ports[3]}",
        "RBAC_TEST_NAMESPACE": record["namespace"], "RBAC_TEST_SUBJECT": record["actor"],
        "RBAC_TEST_TOKEN_FILE": str(root / "admin-token"),
        "RBAC_TEST_ACTOR_TOKEN_FILE": str(root / "actor-token"),
        "DISCOVERY_TEST_URI": f"http://127.0.0.1:{ports[2]}/.well-known/gitstore",
        "DISCOVERY_TEST_READY_URI": f"http://127.0.0.1:{ports[2]}/ready/admin",
        "DISCOVERY_TEST_ADMIN_URI": f"http://127.0.0.1:{ports[2]}/admin/graphql",
        "DISCOVERY_TEST_GIT_URI_TEMPLATE": f"http://127.0.0.1:{ports[3]}/{{namespace}}/{{repository}}",
        "DISCOVERY_TEST_USERNAME": record["admin"],
        "DISCOVERY_TEST_PASSWORD_FILE": str(root / "admin-password"),
        "DISCOVERY_TEST_NAMESPACE": record["namespace"], "DISCOVERY_TEST_REPOSITORY": record["repository"],
        "CAPABILITIES_DISCOVERY_TEST_METADATA_CONTROL_ORIGIN": f"http://127.0.0.1:{ports[1]}",
    }
    # No opt-in flags: namespace/repository, provider grants and fixture review are still required.
    private_write(root / "test-environment.json", json.dumps(values, indent=2))


def issuer_handler(origin):
    class Handler(http.server.BaseHTTPRequestHandler):
        available = True

        def log_message(self, *_):
            pass

        def do_GET(self):
            if not self.available:
                self.send_error(503)
                return
            if self.path == "/.well-known/openid-configuration":
                body = {"issuer": origin, "jwks_uri": origin + "/keys",
                        "authorization_endpoint": origin + "/authorize", "token_endpoint": origin + "/token",
                        "grant_types_supported": ["authorization_code"], "response_types_supported": ["code"],
                        "scopes_supported": ["openid"], "token_endpoint_auth_methods_supported": ["none"],
                        "code_challenge_methods_supported": ["S256"]}
            elif self.path == "/keys":
                # Metadata-only issuer. No OIDC login or generated signed tokens are claimed.
                body = {"keys": []}
            else:
                self.send_error(404)
                return
            value = json.dumps(body).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(value)))
            self.end_headers()
            self.wfile.write(value)

        def do_POST(self):
            length = self.headers.get("Content-Length", "")
            if self.path != "/control" or not length.isdecimal() or not 0 < int(length) <= 64:
                self.send_error(400)
                return
            try:
                value = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if set(value) != {"available"} or not isinstance(value["available"], bool):
                    raise ValueError
            except (ValueError, TypeError):
                self.send_error(400)
                return
            Handler.available = value["available"]
            self.send_response(204)
            self.end_headers()

    return Handler


def issuer(root):
    global REPO
    if not root.is_absolute() or root.parent.name != ".gitstore":
        raise Refused("invalid issuer fixture root")
    REPO = root.parent.parent
    record = load(root)
    address = ("127.0.0.1", record["ports"][1])
    origin = f"http://127.0.0.1:{address[1]}"
    http.server.HTTPServer(address, issuer_handler(origin)).serve_forever()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["prepare", "build", "up", "status", "stop", "down", "_issuer"])
    parser.add_argument("--root", required=True)
    for role in ("api", "cli", "git"):
        parser.add_argument("--" + role)
        parser.add_argument("--" + role + "-receipt")
    parser.add_argument("--scylla-image")
    parser.add_argument("--docker-host")
    parser.add_argument("--docker-id")
    parser.add_argument("--go-module-cache")
    parser.add_argument("--cargo-registry-cache")
    for name in ("api-builder-image", "git-builder-image", "runner-base-image"):
        parser.add_argument("--" + name)
    args = parser.parse_args()
    if args.action == "_issuer":
        issuer(Path(args.root))
        return
    root = checked_root(args.root)
    description = importlib.util.spec_from_file_location("isolated_runner", Path(__file__).with_name("isolated-runner.py"))
    runner = importlib.util.module_from_spec(description)
    description.loader.exec_module(runner)
    runner.base = sys.modules[__name__]
    if args.action == "prepare":
        if any(getattr(args, role) or getattr(args, role + "_receipt") for role in ("api", "cli", "git")):
            raise Refused("host binaries are not Linux runner artifacts; use the isolated image build")
        daemon = daemon_configuration(args.docker_host, args.docker_id)
        runner.prepare(root, daemon=daemon, go_cache=args.go_module_cache, cargo_cache=args.cargo_registry_cache)
    else:
        with locked(root) as record:
            if record.get("mode") != "linux-runner":
                raise Refused("native receipts cannot be adopted by the container lifecycle")
            if args.docker_host or args.docker_id:
                if daemon_configuration(args.docker_host, args.docker_id) != record.get("daemon"):
                    raise Refused("a prepared fixture cannot switch Docker daemons")
            if args.action == "build":
                runner.build(root, record, args.api_builder_image, args.git_builder_image, args.runner_base_image)
            elif args.action == "up":
                if not args.scylla_image:
                    raise Refused("up requires an explicitly supplied locally available Scylla image")
                runner.start(root, record, args.scylla_image)
            elif args.action in ("stop", "down"):
                runner.stop(root, record, remove=args.action == "down")
            else:
                print(json.dumps(runner.status(root, record)))


if __name__ == "__main__":
    try:
        main()
    except PermissionError:
        print("isolated deployment permission denied; preserve its receipt", file=sys.stderr)
        sys.exit(2)
    except AmbiguousCreation:
        print("isolated creation outcome is ambiguous; retain its receipt and run verified down", file=sys.stderr)
        sys.exit(2)
    except MissingCachedImage as error:
        print(str(error), file=sys.stderr)
        sys.exit(2)
    except GoDependencyError as error:
        print(str(error) + "; no download attempted; preserve its receipt", file=sys.stderr)
        sys.exit(2)
    except CargoDependencyError as error:
        print(str(error) + "; no download attempted; preserve its receipt", file=sys.stderr)
        sys.exit(2)
    except (Refused, OSError, ValueError, KeyError, subprocess.SubprocessError):
        print("isolated deployment refused; preserve its receipt and private files", file=sys.stderr)
        sys.exit(2)
