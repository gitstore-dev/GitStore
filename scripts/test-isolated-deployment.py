#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

import contextlib
import copy
import errno
import http.server
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import shlex
import socket
import socketserver
import stat
import subprocess
import sys
import tarfile
import tomllib
import threading
import urllib.error
import unittest
from unittest.mock import Mock, patch
import uuid
import warnings
import zipfile


sys.dont_write_bytecode = True
SPEC = importlib.util.spec_from_file_location("deployment", Path(__file__).with_name("isolated-deployment.py"))
deployment = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(deployment)
RUNNER_SPEC = importlib.util.spec_from_file_location("runner", Path(__file__).with_name("isolated-runner.py"))
runner = importlib.util.module_from_spec(RUNNER_SPEC)
RUNNER_SPEC.loader.exec_module(runner)
runner.base = deployment


def start_attestation(record):
    manifest = {"sourceRevision": "1" * 40, "files": []}
    proof = {"schemaVersion": 1, "workingTreeSnapshot": True, "profiled": False,
             "sourceSHA256": record["sourceSHA256"], "sourceRevision": manifest["sourceRevision"],
             "integrationSourceSHA256": runner.manifest_hash([]),
             "artifacts": {role: {"sha256": "f" * 64, "bytes": 64, "architecture": "arm64",
                                  "buildKind": ("repository-owned-rbac" if role == "api"
                                                else "repository-owned-integration"
                                                if role == runner.CAPABILITIES_TEST_ARTIFACT
                                                else "repository-release")}
                           for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT)}}
    return manifest, proof


class DeploymentTests(unittest.TestCase):
    def setUp(self):
        parent = deployment.REPO / ".gitstore"
        self.assertFalse(parent.is_symlink())
        parent.mkdir(mode=0o700, exist_ok=True)
        self.root = parent / ("isolated-safety-" + uuid.uuid4().hex)
        self.root.mkdir(mode=0o700)
        info = self.root.stat()
        self.record = {
            "schemaVersion": 1, "owner": uuid.uuid4().hex, "root": str(self.root),
            "device": info.st_dev, "inode": info.st_ino, "uid": os.getuid(),
            "container": None, "processes": [], "name": "test-owned", "admin": "test-admin",
            "actor": "test-actor", "namespace": "test-namespace", "repository": "catalog",
            "audience": "https://isolated.example.test/test",
            "network": None,
        }
        self.record["name"] = "gitstore-isolated-" + self.record["owner"]
        deployment.private_write(self.root / "owner", self.record["owner"])
        deployment.private_write(self.root / "lock", "")
        deployment.save(self.root, self.record)

    def tearDown(self):
        # This test created the entire directory exclusively; never remove a replacement.
        info = self.root.stat()
        self.assertEqual([info.st_dev, info.st_ino], [self.record["device"], self.record["inode"]])
        self.assertEqual((self.root / "owner").read_text(), self.record["owner"])
        self.assertFalse(self.root.is_symlink())
        shutil.rmtree(self.root)

    def test_prepare_never_adopts_existing_directory(self):
        before = (self.root / "ownership.json").read_bytes()
        with patch.object(deployment, "command") as commands:
            with self.assertRaises(FileExistsError):
                deployment.prepare(self.root, [])
        commands.assert_not_called()
        self.assertEqual(before, (self.root / "ownership.json").read_bytes())

    def test_symlink_root_and_outside_worktree_are_rejected(self):
        link = self.root / "link"
        link.symlink_to(self.root, target_is_directory=True)
        for path in (link, deployment.REPO, deployment.REPO / ".gitstore"):
            with self.subTest(path=path), self.assertRaises(deployment.Refused):
                deployment.checked_root(path)

    def test_receipt_tampering_prevents_any_cleanup(self):
        record = dict(self.record, inode=self.record["inode"] + 1)
        deployment.save(self.root, record)
        with patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            with self.assertRaises(deployment.Refused):
                with deployment.locked(self.root) as loaded:
                    deployment.stop(self.root, loaded)
        docker.assert_not_called()
        kill.assert_not_called()

    def test_concurrent_lifecycle_action_is_refused(self):
        with deployment.locked(self.root):
            with self.assertRaises(deployment.Refused):
                with deployment.locked(self.root):
                    self.fail("second lifecycle action acquired the same deployment")

    def test_waiting_action_loads_receipt_after_acquiring_lock(self):
        waiting, proceed = threading.Event(), threading.Event()
        observed, errors = [], []
        flock = deployment.fcntl.flock
        def delayed_flock(descriptor, operation):
            if threading.current_thread().name == "delayed-lifecycle":
                waiting.set()
                if not proceed.wait(5):
                    raise TimeoutError("test did not release lifecycle action")
            return flock(descriptor, operation)
        def delayed_action():
            try:
                with deployment.locked(self.root) as record:
                    observed.append(record.get("state"))
            except Exception as error:
                errors.append(error)
        with patch.object(deployment.fcntl, "flock", side_effect=delayed_flock):
            thread = threading.Thread(target=delayed_action, name="delayed-lifecycle")
            thread.start()
            try:
                self.assertTrue(waiting.wait(5))
                with deployment.locked(self.root) as record:
                    record["state"] = "newer"
                    deployment.save(self.root, record)
            finally:
                proceed.set()
                thread.join(5)
        self.assertFalse(thread.is_alive())
        self.assertEqual(errors, [])
        self.assertEqual(observed, ["newer"])

    def test_receipt_and_lock_symlinks_are_not_followed(self):
        receipt = self.root / "ownership.json"
        saved = receipt.read_bytes()
        receipt.unlink()
        receipt.symlink_to(self.root / "owner")
        with self.assertRaises(deployment.Refused):
            deployment.load(self.root)
        receipt.unlink()
        deployment.private_write(receipt, saved.decode())
        (self.root / "lock").unlink()
        (self.root / "lock").symlink_to(self.root / "owner")
        with self.assertRaises(OSError):
            with deployment.locked(self.root):
                self.fail("symlink lock was followed")

    def test_private_write_never_overwrites_existing_secret(self):
        path = self.root / "password"
        deployment.private_write(path, "original")
        with self.assertRaises(FileExistsError):
            deployment.private_write(path, "replacement")
        self.assertEqual(path.read_text(), "original")

    def test_container_cleanup_requires_id_label_image_and_storage(self):
        record = dict(self.record, container="container-id", image="sha256:owned", network="a" * 64)
        item = {
            "Id": "container-id", "Name": "/" + self.record["name"],
            "Config": {"Image": "sha256:owned", "Labels": {deployment.LABEL: self.record["owner"]}},
            "HostConfig": {"NetworkMode": record["network"]},
            "NetworkSettings": {"Networks": {"private": {"NetworkID": record["network"]}}},
            "State": {"Running": True},
            "Mounts": [{"Type": "bind", "Source": str(self.root / "scylla"),
                        "Destination": "/var/lib/scylla"}],
        }
        self.assertTrue(deployment.container_owned(record, [item]))
        for change in (
            {"Id": "other"}, {"Name": "/other"},
            {"Config": {"Image": "sha256:other", "Labels": {deployment.LABEL: self.record["owner"]}}},
            {"Config": {"Image": "sha256:owned", "Labels": {deployment.LABEL: "other"}}},
            {"Mounts": [{"Type": "volume", "Source": "shared", "Destination": "/var/lib/scylla"}]},
            {"HostConfig": {"NetworkMode": "bridge"}},
            {"NetworkSettings": {"Networks": {"private": {"NetworkID": "different"}}}},
        ):
            with self.subTest(change=change):
                self.assertFalse(deployment.container_owned(record, [dict(item, **change)]))
        self.assertFalse(deployment.container_owned(record, []))

    def test_one_unowned_process_blocks_all_destructive_effects(self):
        record = dict(self.record, processes=[{"pid": 111, "procIdentity": [1, 2, 3]},
                                             {"pid": 222, "procIdentity": [1, 4, 5]}], container="owned")
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment.os, "pidfd_open", side_effect=[91, 92], create=True), \
                patch.object(deployment.os, "close") as close, \
                patch.object(deployment.select, "select", return_value=([], [], [])), \
                patch.object(deployment, "process_owned", side_effect=[True, deployment.Refused("reused")]), \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send, \
                patch.object(deployment.os, "kill") as kill, patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, record)
        kill.assert_not_called()
        send.assert_not_called()
        docker.assert_not_called()
        self.assertEqual([call.args[0] for call in close.call_args_list], [92, 91])

    def test_bad_container_blocks_signals_to_otherwise_owned_processes(self):
        record = dict(self.record, processes=[{"pid": 111}], container="wrong")
        with patch.object(deployment, "held_processes", return_value=contextlib.nullcontext([({}, 91)])), \
                patch.object(deployment, "inspect_container", side_effect=deployment.Refused("wrong")), \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send:
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, record)
        send.assert_not_called()

    def test_group_signals_and_invalid_process_ids_are_rejected_before_probing(self):
        for pid in (0, -1, -222, True, "222"):
            with self.subTest(pid=pid), patch.object(deployment.os, "kill") as kill:
                with self.assertRaises(deployment.Refused):
                    deployment.process_owned(self.root, {"pid": pid})
                kill.assert_not_called()

    def test_container_alias_is_rejected_before_docker_access(self):
        with patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.inspect_container(self.root, dict(self.record, container="shared-scylla"))
        docker.assert_not_called()

    def test_network_cleanup_requires_private_identity_and_exclusive_membership(self):
        record = dict(self.record, network="a" * 64, container="c" * 64)
        item = {"Id": record["network"], "Name": record["name"] + "-database",
                "Labels": {deployment.LABEL: record["owner"]}, "Driver": "bridge",
                "Internal": True, "Containers": {record["container"]: {}}}
        self.assertTrue(deployment.network_owned(record, [item]))
        for change in ({"Id": "b" * 64}, {"Name": "bridge"}, {"Labels": {}},
                       {"Driver": "host"}, {"Internal": False},
                       {"Containers": {record["container"]: {}, "foreign": {}}}):
            with self.subTest(change=change):
                self.assertFalse(deployment.network_owned(record, [dict(item, **change)]))
        self.assertFalse(deployment.network_owned(record, []))
        self.assertFalse(deployment.network_owned(dict(record, container=None), [item]))

    def test_network_alias_is_rejected_without_docker_access(self):
        with patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.inspect_network(self.root, dict(self.record, network="bridge"))
        docker.assert_not_called()

    def test_network_creation_never_adopts_preexisting_resources(self):
        before = (self.root / "ownership.json").read_bytes()
        with patch.object(deployment, "docker", return_value=b"already-existing\n") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.create_network(self.root, self.record)
        self.assertEqual(docker.call_count, 1)
        self.assertEqual(docker.call_args.args[1:3], ("network", "ls"))
        self.assertEqual(before, (self.root / "ownership.json").read_bytes())

    def test_new_network_intent_precedes_creation_and_verified_id_is_receipted_after_inspection(self):
        def inspect(root, record):
            durable = deployment.load(root)
            self.assertIsNone(durable["network"])
            self.assertEqual(durable["creationIntents"]["network"]["state"], "pending")
            self.assertEqual(record["network"], "a" * 64)
        with patch.object(deployment, "docker", side_effect=[b"", ("a" * 64).encode()]) as docker, \
                patch.object(deployment, "inspect_network", side_effect=inspect):
            deployment.create_network(self.root, self.record)
        self.assertEqual(deployment.load(self.root)["network"], "a" * 64)
        self.assertIn("--internal", docker.call_args.args)
        self.assertIn(deployment.LABEL + "=" + self.record["owner"], docker.call_args.args)

    def test_foreign_network_members_block_signals_and_container_cleanup(self):
        record = dict(self.record, processes=[{"pid": 111}], container="c" * 64, network="a" * 64)
        with patch.object(deployment, "held_processes", return_value=contextlib.nullcontext([({}, 91)])), \
                patch.object(deployment, "inspect_network", side_effect=deployment.Refused("foreign member")), \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send, \
                patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, record)
        send.assert_not_called()
        docker.assert_not_called()

    def test_failed_network_removal_preserves_precise_partial_cleanup_receipt(self):
        record = dict(self.record, processes=[], container="c" * 64, network="a" * 64)
        def docker(_root, *args):
            if args[:2] == ("network", "rm"):
                self.assertIsNone(deployment.load(self.root)["container"])
                raise deployment.Refused("retained network")
        with patch.object(deployment, "inspect_network"), patch.object(deployment, "inspect_container"), \
                patch.object(deployment, "docker", side_effect=docker):
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, record)
        saved = deployment.load(self.root)
        self.assertIsNone(saved["container"])
        self.assertEqual(saved["network"], "a" * 64)
        self.assertTrue((self.root / "owner").exists())

    def test_platform_without_pidfds_refuses_start_and_native_cleanup_before_effects(self):
        record = dict(self.record, state="prepared", artifacts={})
        for role in ("api", "cli", "git"):
            deployment.private_write(self.root / role, "test-only-artifact")
            record["artifacts"][role] = deployment.digest(self.root / role)
        with patch.object(deployment.sys, "platform", "darwin"), \
                patch.object(deployment, "docker") as docker, \
                patch.object(deployment.os, "kill") as kill, \
                patch.object(deployment.subprocess, "Popen") as spawn:
            with self.assertRaises(deployment.Refused):
                deployment.start(self.root, record, "locally-cached-image")
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, dict(record, processes=[{"pid": 111}]))
        docker.assert_not_called()
        kill.assert_not_called()
        spawn.assert_not_called()
        self.assertFalse((self.root / "scylla").exists())

    def test_native_teardown_holds_handle_before_identity_and_never_signals_numeric_pid(self):
        item = {"pid": 111, "procIdentity": [1, 2, 3]}
        record = dict(self.record, processes=[item])
        events = []
        def opened(pid, flags):
            events.append(("open", pid))
            return 91
        def verified(_root, observed):
            self.assertEqual(events, [("open", 111)])
            events.append(("verify", observed["pid"]))
            observed["pid"] = 222  # A subsequent numeric identity cannot redirect the held handle.
            return True
        original_close = os.close
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment.os, "pidfd_open", side_effect=opened, create=True), \
                patch.object(deployment.os, "close", side_effect=lambda fd: None if fd == 91 else original_close(fd)) as close, \
                patch.object(deployment.select, "select", side_effect=[([], [], []), ([91], [], [])]), \
                patch.object(deployment, "process_owned", side_effect=verified), \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send, \
                patch.object(deployment.os, "kill") as kill:
            deployment.stop(self.root, record)
        send.assert_called_once_with(91, deployment.signal.SIGTERM)
        self.assertEqual(sum(call.args == (91,) for call in close.call_args_list), 1)
        kill.assert_not_called()

    def test_exited_kernel_handle_never_signals_a_reused_numeric_pid(self):
        record = dict(self.record, processes=[{"pid": 111, "procIdentity": [1, 2, 3]}])
        original_close = os.close
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment.os, "pidfd_open", return_value=91, create=True), \
                patch.object(deployment.os, "close", side_effect=lambda fd: None if fd == 91 else original_close(fd)) as close, \
                patch.object(deployment.select, "select", return_value=([91], [], [])), \
                patch.object(deployment, "process_owned") as verify, \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send, \
                patch.object(deployment.os, "kill") as kill:
            deployment.stop(self.root, record)
        send.assert_not_called()
        verify.assert_not_called()
        kill.assert_not_called()
        self.assertEqual(sum(call.args == (91,) for call in close.call_args_list), 1)

    def test_changed_kernel_identity_blocks_pidfd_signals(self):
        deployment.private_write(self.root / "git", "test-only-artifact")
        item = {"pid": 111, "procIdentity": [1, 2, 3], "executable": "git", "stamp": "owned",
                "sha256": deployment.digest(self.root / "git")}
        with patch.object(deployment, "require_pidfds"), patch.object(deployment.sys, "platform", "linux"), \
                patch.object(deployment.os, "pidfd_open", return_value=91, create=True), \
                patch.object(deployment.os, "close"), \
                patch.object(deployment.select, "select", return_value=([], [], [])), \
                patch.object(deployment.os, "kill"), \
                patch.object(deployment, "process_stamp", return_value="owned"), \
                patch.object(deployment, "proc_identity", return_value=[1, 4, 3]), \
                patch.object(deployment.signal, "pidfd_send_signal", create=True) as send, \
                patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.stop(self.root, dict(self.record, processes=[item]))
        send.assert_not_called()
        docker.assert_not_called()

    def test_native_spawn_refuses_automatic_or_competing_child_reaper(self):
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment.signal, "getsignal", return_value=deployment.signal.SIG_IGN), \
                patch.object(deployment.subprocess, "Popen") as spawn:
            with self.assertRaises(deployment.Refused):
                deployment.start_process(self.root, self.record, "git", [], {})
        spawn.assert_not_called()

    def test_failed_native_receipt_save_stops_its_unreaped_direct_child(self):
        deployment.private_write(self.root / "git", "test-only-artifact")
        record = dict(self.record, artifacts={"git": deployment.digest(self.root / "git")})
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment.subprocess, "Popen") as spawn, \
                patch.object(deployment, "process_stamp", return_value="owned"), \
                patch.object(deployment, "proc_identity", return_value=[1, 2, 3]), \
                patch.object(deployment, "save", side_effect=OSError("test-only write failure")):
            with self.assertRaises(OSError):
                deployment.start_process(self.root, record, "git", [], {})
        spawn.return_value.terminate.assert_called_once_with()
        spawn.return_value.wait.assert_called_once_with(timeout=10)

    def test_native_start_retries_only_transient_empty_command_lines(self):
        deployment.private_write(self.root / "git", "test-only-artifact")
        for failure, stamps, times, succeeds in (
                ("transient", [deployment.ProcessCommandLineUnavailable(), "owned"], [0, 0.1], True),
                ("persistent", [deployment.ProcessCommandLineUnavailable()], [0, 1.1], False),
                ("other", [deployment.Refused("other refusal")], [0], False)):
            with self.subTest(failure=failure):
                record = dict(self.record, processes=[], artifacts={"git": deployment.digest(self.root / "git")})
                with patch.object(deployment, "require_native_startup"), \
                        patch.object(deployment.subprocess, "Popen") as spawn, \
                        patch.object(deployment, "process_stamp", side_effect=stamps) as stamp, \
                        patch.object(deployment, "proc_identity", return_value=[1, 2, 3]), \
                        patch.object(deployment, "save"), \
                        patch.object(deployment.time, "monotonic", side_effect=times), \
                        patch.object(deployment.time, "sleep"):
                    if succeeds:
                        deployment.start_process(self.root, record, "git", [], {})
                        self.assertEqual(stamp.call_count, 2)
                        self.assertEqual(record["processes"][0]["stamp"], "owned")
                        spawn.return_value.terminate.assert_not_called()
                    else:
                        with self.assertRaises(deployment.Refused):
                            deployment.start_process(self.root, record, "git", [], {})
                        self.assertEqual(stamp.call_count, 1)
                        spawn.return_value.terminate.assert_called_once_with()
                        spawn.return_value.wait.assert_called_once_with(timeout=10)

    @unittest.skipUnless(sys.platform == "linux" and hasattr(os, "pidfd_open")
                         and hasattr(deployment.signal, "pidfd_send_signal"),
                         "real kernel lifecycle regression requires Linux pidfds")
    def test_real_pidfd_teardown_of_fresh_owned_python_child(self):
        for directory in ("home", "scratch"):
            (self.root / directory).mkdir(mode=0o700)
        deployment.private_write(self.root / "issuer.py", "import time\nwhile True:\n    time.sleep(1)\n")
        record = dict(self.record, artifacts={"python": deployment.digest(sys.executable)})
        child = deployment.start_process(
            self.root, record, "python", [str(self.root / "issuer.py")],
            deployment.environment(self.root), program=sys.executable)
        try:
            self.assertTrue(deployment.process_owned(self.root, record["processes"][0]))
            with patch.object(deployment, "docker") as docker:
                deployment.stop(self.root, record)
            docker.assert_not_called()
            self.assertEqual(child.wait(timeout=5), -deployment.signal.SIGTERM)
        finally:
            if child.poll() is None:
                child.terminate()
                child.wait(timeout=5)

    def test_linux_process_stamp_uses_kernel_identity_and_exact_command_line(self):
        identity = ["fixture-boot", 1, 2, 3]
        with patch.object(deployment.sys, "platform", "linux"), \
                patch.object(deployment, "proc_identity", return_value=identity), \
                patch.object(Path, "read_bytes", side_effect=[b"python\0issuer.py\0",
                                                             b"python\0other.py\0", b""]), \
                patch.object(deployment, "command") as command:
            first = deployment.process_stamp(123)
            self.assertIn("issuer.py", first)
            self.assertNotEqual(first, deployment.process_stamp(123))
            with self.assertRaises(deployment.Refused):
                deployment.process_stamp(123)
            command.assert_not_called()

    @contextlib.contextmanager
    def mocked_start(self):
        record = dict(self.record, state="prepared", artifacts={})
        for role in ("api", "cli", "git"):
            deployment.private_write(self.root / role, "test-only-artifact")
            record["artifacts"][role] = deployment.digest(self.root / role)
        for filename in ("rpc-secret", "jwt-secret"):
            deployment.private_write(self.root / filename, "fixture-only-secret")
        def docker(_root, *args):
            if args[:2] == ("image", "inspect"):
                return json.dumps([{"Id": "sha256:" + "b" * 64}]).encode()
            if args[:2] == ("container", "create"):
                self.assertEqual(args[args.index("--network") + 1], "a" * 64)
                return ("c" * 64).encode()
            return b""
        def network(_root, observed):
            observed["network"] = "a" * 64
            deployment.save(self.root, observed)
        def spawn(_root, observed, role, args, env, program=None):
            if role == "python":
                self.assertEqual(deployment.load(self.root)["ports"], observed["ports"])
                self.assertIn("python", deployment.load(self.root)["artifacts"])
            observed["processes"].append({"pid": 100 + len(observed["processes"]), "executable": role})
            deployment.save(self.root, observed)
        inspected = {"State": {"Running": True},
                     "NetworkSettings": {"Ports": {"9042/tcp": [{"HostIp": "127.0.0.1", "HostPort": "29042"}]}}}
        with patch.object(deployment, "require_pidfds"), \
                patch.object(deployment, "docker", side_effect=docker), \
                patch.object(deployment, "create_network", side_effect=network), \
                patch.object(deployment, "inspect_network"), \
                patch.object(deployment, "inspect_container", return_value=inspected), \
                patch.object(deployment, "start_process", side_effect=spawn), \
                patch.object(deployment, "await_endpoint") as ready, \
                patch.object(deployment, "write_test_environment") as environment, \
                patch.object(deployment, "process_owned", return_value=True) as live, \
                patch.object(deployment, "listener_owned", return_value=True):
            yield record, ready, environment, live

    def test_start_persists_issuer_ports_and_requires_git_after_both_api_routes(self):
        with self.mocked_start() as (record, ready, _, _):
            deployment.start(self.root, record, "locally-cached-image")
        self.assertEqual([call.args[1]["executable"] for call in ready.call_args_list],
                         ["python", "api", "api", "git"])
        self.assertEqual(ready.call_args.args[2:], (record["ports"][0], None))
        self.assertEqual(record["state"], "started-unqualified")

    def test_missing_git_listener_cannot_publish_start_success(self):
        with self.mocked_start() as (record, ready, environment, _):
            def gate(_root, item, _port, path):
                if path is None:
                    raise deployment.Refused("Git listener never became ready")
            ready.side_effect = gate
            with self.assertRaises(deployment.Refused):
                deployment.start(self.root, record, "locally-cached-image")
            environment.assert_not_called()
        self.assertNotEqual(record["state"], "started-unqualified")

    def test_process_exit_during_login_cannot_publish_start_success(self):
        with self.mocked_start() as (record, _, environment, live):
            def login(*_):
                live.return_value = False
            environment.side_effect = login
            with self.assertRaises(deployment.Refused):
                deployment.start(self.root, record, "locally-cached-image")
        self.assertNotEqual(record["state"], "started-unqualified")

    def test_configuration_failure_closes_all_reserved_listeners(self):
        ports, listeners = deployment.reserve_ports(10)
        with self.mocked_start() as (record, _, _, _), \
                patch.object(deployment, "reserve_ports", return_value=(ports, listeners)), \
                patch.object(deployment, "configuration", side_effect=deployment.Refused("invalid input")):
            try:
                with self.assertRaises(deployment.Refused):
                    deployment.start(self.root, record, "locally-cached-image")
                self.assertTrue(all(listener.fileno() == -1 for listener in listeners))
            finally:
                for listener in listeners:
                    listener.close()

    def test_listener_requires_exact_recorded_pid_and_loopback_port(self):
        for output, expected in ((b"p111\nn127.0.0.1:22000\n", True),
                                 (b"p222\nn127.0.0.1:22000\n", False),
                                 (b"p111\nn127.0.0.1:22001\n", False),
                                 (b"p111\nn*:22000\n", False)):
            with self.subTest(output=output), patch.object(deployment, "process_owned", return_value=True), \
                    patch.object(deployment.sys, "platform", "darwin"), \
                    patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], 0, output, b"")):
                self.assertEqual(deployment.listener_owned(self.root, {"pid": 111}, 22000), expected)

    def test_linux_listener_matches_owned_socket_and_approved_address(self):
        proc = self.root / "proc"
        fd = proc / "111" / "fd"
        net = proc / "111" / "net"
        fd.mkdir(parents=True)
        net.mkdir()
        (fd / "3").symlink_to("socket:[12345]")
        table = net / "tcp"
        def write_listener(address, inode):
            table.write_text("header\n"
                             f"0: {address}:55F0 00000000:0000 0A 0:0 00:0 0 0 0 {inode}\n")
        def proc_path(value):
            return proc / str(value).removeprefix("/proc/")
        item = {"pid": 111, "publishedPorts": [22000]}
        with patch.object(deployment.sys, "platform", "linux"), \
                patch.object(deployment, "Path", side_effect=proc_path), \
                patch.object(deployment, "process_owned", return_value=True):
            write_listener("00000000", 12345)
            self.assertTrue(deployment.listener_owned(self.root, item, 22000))
            self.assertFalse(deployment.listener_owned(self.root, {"pid": 111}, 22000))
            write_listener("0100007F", 12345)
            self.assertTrue(deployment.listener_owned(self.root, {"pid": 111}, 22000))
            write_listener("0100007F", 54321)
            self.assertFalse(deployment.listener_owned(self.root, item, 22000))

    def test_listener_permission_denial_stops_without_retry_or_secret_output(self):
        denied = subprocess.CompletedProcess([], 1, b"", b"access denied: fixture-only-secret")
        with patch.object(deployment, "process_owned", return_value=True), \
                patch.object(deployment.sys, "platform", "darwin"), \
                patch.object(subprocess, "run", return_value=denied) as observe, \
                patch.object(deployment.time, "sleep") as sleep:
            with self.assertRaises(PermissionError) as caught:
                deployment.await_endpoint(self.root, {"pid": 111}, 22000, None)
        self.assertEqual(observe.call_count, 1)
        sleep.assert_not_called()
        self.assertNotIn("fixture-only-secret", str(caught.exception))

    def test_status_permission_denial_stops_before_observing_another_process(self):
        record = dict(self.record, processes=[{"pid": 111, "executable": "git"},
                                             {"pid": 222, "executable": "api"}])
        with patch.object(deployment, "process_owned", side_effect=PermissionError("test-only denial")) as observe:
            with self.assertRaises(PermissionError):
                deployment.deployment_status(self.root, record)
        self.assertEqual(observe.call_count, 1)

    def test_status_reports_exited_and_unverified_processes_instead_of_record_count(self):
        record = dict(self.record, state="started-unqualified", ports=[22000],
                      processes=[{"pid": 111, "executable": "git"}, {"pid": 222, "executable": "api"},
                                 {"pid": 333, "executable": "api"}])
        with patch.object(deployment, "process_owned", side_effect=[True, False, deployment.Refused("changed")]), \
                patch.object(deployment, "listener_owned", return_value=False):
            status = deployment.deployment_status(self.root, record)
        self.assertEqual(status["liveProcesses"], 1)
        self.assertEqual([item["state"] for item in status["processes"]], ["live", "exited", "unverified"])
        self.assertEqual(status["state"], "not-ready")
        self.assertFalse(status["gitReady"])

    def test_up_refuses_changed_artifacts_before_contacting_docker(self):
        record = dict(self.record, state="prepared", artifacts={"api": "unmatched"})
        deployment.private_write(self.root / "api", "different")
        with patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.start(self.root, record, "scylla")
        docker.assert_not_called()

    def test_up_never_restarts_or_adopts_a_partial_deployment(self):
        record = dict(self.record, state="starting", container="owned")
        with patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                deployment.start(self.root, record, "scylla")
        docker.assert_not_called()

    def test_listener_retry_does_not_accept_another_process(self):
        item = {"pid": 111}
        own = subprocess.CompletedProcess(["lsof"], 0, b"p111\nn127.0.0.1:22000\n", b"")
        absent = subprocess.CompletedProcess(["lsof"], 1, b"", b"")
        with patch.object(deployment, "process_owned", return_value=True), \
                patch.object(deployment.sys, "platform", "darwin"), \
                patch.object(subprocess, "run", side_effect=[absent, own]) as observation, \
                patch.object(deployment.time, "sleep"), patch.object(deployment, "request") as request:
            deployment.await_endpoint(self.root, item, 22000, "/ready/admin")
        self.assertEqual(observation.call_count, 2)
        request.assert_called_once_with("http://127.0.0.1:22000/ready/admin")
        self.assertIn("-a", observation.call_args.args[0])
        self.assertIn("-p", observation.call_args.args[0])

    def test_stop_preserves_container_down_removes_only_its_exact_id(self):
        for remove in (False, True):
            record = dict(self.record, processes=[], container="owned", network="network-owned")
            with patch.object(deployment, "inspect_container"), patch.object(deployment, "inspect_network"), \
                    patch.object(deployment, "docker") as docker:
                deployment.stop(self.root, record, remove=remove)
            expected = [("container", "rm", "owned"), ("network", "rm", "network-owned")] \
                if remove else [("container", "stop", "owned")]
            self.assertEqual([call.args[1:] for call in docker.call_args_list], expected)
            self.assertTrue((self.root / "owner").exists(), "private files must be retained")

    def test_ambient_credentials_and_proxies_are_not_inherited(self):
        with patch.dict(os.environ, {"ADMIN_PASSWORD": "secret", "HTTP_PROXY": "http://shared",
                                    "DOCKER_CONFIG": "/operator", "GITSTORE_API__DATASTORE__SCYLLA__HOSTS": "shared"}):
            env = deployment.environment(self.root)
        for key in ("ADMIN_PASSWORD", "HTTP_PROXY", "DOCKER_CONFIG",
                    "GITSTORE_API__DATASTORE__SCYLLA__HOSTS"):
            self.assertNotIn(key, env)
        self.assertEqual(env["HOME"], str(self.root / "home"))

    def test_child_failure_never_exposes_secret_output(self):
        result = subprocess.CompletedProcess(["helper"], 1, b"private-token", b"private-password")
        with patch.object(subprocess, "run", return_value=result), self.assertRaises(deployment.Refused) as caught:
            deployment.command(["helper"])
        self.assertNotIn("private", str(caught.exception))

    def test_permission_denial_is_not_a_retryable_readiness_error(self):
        result = subprocess.CompletedProcess(["helper"], 1, b"", b"permission denied: private-token")
        with patch.object(subprocess, "run", return_value=result), self.assertRaises(PermissionError) as caught:
            deployment.command(["helper"])
        self.assertNotIn("private-token", str(caught.exception))

    def test_reserved_ports_are_unique_loopback_and_remain_reserved(self):
        ports, listeners = deployment.reserve_ports(10)
        try:
            self.assertEqual(len(set(ports)), 10)
            self.assertTrue(all(listener.getsockname()[0] == "127.0.0.1" for listener in listeners))
            with self.assertRaises(OSError):
                import socket
                with socket.socket() as competitor:
                    competitor.bind(("127.0.0.1", ports[0]))
        finally:
            for listener in listeners:
                listener.close()

    def test_fresh_metadata_issuer_control_is_bounded_and_recovers(self):
        server = deployment.http.server.HTTPServer(("127.0.0.1", 0), deployment.issuer_handler("http://fixture"))
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        origin = f"http://127.0.0.1:{server.server_port}"
        try:
            metadata = json.loads(deployment.request(origin + "/.well-known/openid-configuration"))
            self.assertEqual(metadata["issuer"], "http://fixture")
            deployment.request(origin + "/control", b'{"available":false}')
            with self.assertRaises(urllib.error.HTTPError) as caught:
                deployment.request(origin + "/.well-known/openid-configuration")
            self.assertEqual(caught.exception.code, 503)
            with self.assertRaises(urllib.error.HTTPError):
                deployment.request(origin + "/control", b'{"available":"true"}')
            deployment.request(origin + "/control", b'{"available":true}')
            self.assertEqual(metadata, json.loads(deployment.request(origin + "/.well-known/openid-configuration")))
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)
            self.assertFalse(thread.is_alive())

    def test_generated_config_is_private_and_two_routes_have_explicit_ports(self):
        deployment.private_write(self.root / "rpc-secret", "test-rpc-secret")
        deployment.private_write(self.root / "jwt-secret", "test-jwt-secret")
        configs = deployment.configuration(self.root, self.record, list(range(20000, 20010)), "127.0.0.1:29042")
        for cfg in configs:
            parsed = tomllib.loads(deployment.render_config(cfg))
            self.assertEqual(parsed, cfg)
            api = cfg["api"]
            self.assertEqual(api["authorization"]["provider"], "opa")
            self.assertEqual(api["datastore"]["scylla"]["hosts"], ["127.0.0.1:29042"])
            self.assertEqual(api["authentication"]["simple"]["users_file"], str(self.root / "users.yaml"))
            self.assertEqual(api["discovery"]["required_features"],
                             ["discovery@1", "admin.self-access-review@1"])
            self.assertEqual(api["discovery"]["endpoints"][2]["role"], "git")
            websocket = api["discovery"]["endpoints"][1]
            self.assertEqual(websocket["protocol"], "graphql-transport-ws")
            self.assertEqual(websocket["authentication"]["credentials"], [
                {"provider_id": "password", "scheme": "bearer", "deliveries": ["connection_init_authorization"]},
            ])
            self.assertNotIn("/etc/gitstore", json.dumps(cfg))
            for role in ("admin", "smart_http", "catalog", "storefront"):
                self.assertEqual(api[role]["bind_host"], "127.0.0.1")
        self.assertNotEqual(configs[0]["api"]["admin_port"], configs[1]["api"]["admin_port"])
        self.assertEqual(configs[0]["git_service"], configs[1]["git_service"])
        self.assertEqual(configs[0]["git_service"]["bind_host"], "127.0.0.1")

    @unittest.skipUnless(os.environ.get("ISOLATED_DEPLOYMENT_GO"), "optional installed-Go CLI validation")
    def test_generated_config_passes_actual_cli_without_any_deployment(self):
        go = os.environ["ISOLATED_DEPLOYMENT_GO"]
        for directory in ("home", "scratch"):
            (self.root / directory).mkdir(mode=0o700)
        for filename in ("rpc-secret", "jwt-secret"):
            deployment.private_write(self.root / filename, "fixture-only-" + "a" * 40)
        policy = ("apiVersion: rbac.authorization.gitstore.dev/v1beta1\n"
                  "kind: RbacLocalConfiguration\ndefaultDeny: true\nclusterRoles: {}\n")
        deployment.private_write(self.root / "policy.yaml", policy)
        cfg = deployment.configuration(self.root, self.record, list(range(20000, 20010)), "127.0.0.1:29042")[0]
        deployment.private_write(self.root / "api.toml", deployment.render_config(cfg))
        env = deployment.environment(self.root)
        for name in ("GOMODCACHE", "GOCACHE"):
            if os.environ.get("ISOLATED_DEPLOYMENT_" + name):
                env[name] = os.environ["ISOLATED_DEPLOYMENT_" + name]
        identity = subprocess.run(
            [go, "run", "./cmd/server", "gitctl", "users", "add",
             "--file", str(self.root / "users.yaml"), "--username", "fixture-actor",
             "--display-name", "Fixture actor", "--email", "fixture-actor@example.test", "--password-stdin"],
            input=b"fixture-only-password\n", cwd=deployment.REPO / "gitstore-api", env=env,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180)
        self.assertEqual(identity.returncode, 0, identity.stderr.decode())
        self.assertNotIn(b"fixture-only-password", (self.root / "users.yaml").read_bytes())
        result = subprocess.run(
            [go, "run", "./cmd/server", "gitctl", "validate-local-config",
             "--config-file", str(self.root / "api.toml"), "--policy-file", str(self.root / "policy.yaml")],
            cwd=deployment.REPO / "gitstore-api", env=env,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180)
        self.assertEqual(result.returncode, 0, result.stderr.decode())
        self.assertIn(b"Configuration and RBAC policy are valid", result.stdout)


class HostStatusTests(unittest.TestCase):
    def test_running_status_forwards_control_response_and_checks_owner(self):
        root = Path("/fixture")
        owner = "a" * 32
        record = {"owner": owner, "runner": "b" * 64}
        response = {"owner": owner, "state": "failed", "qualification": False,
                    "failureStage": "git-start", "failureKind": "unexpected"}
        with patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}) as inspect, \
                patch.object(deployment, "docker", return_value=json.dumps(response).encode()) as docker:
            self.assertEqual(runner.status(root, record), response)
            self.assertEqual(inspect.call_count, 2)
            args, kwargs = docker.call_args
            self.assertEqual(args[:4], (root, "exec", "--interactive", record["runner"]))
            self.assertEqual(json.loads(kwargs["data"]), {"method": "status", "owner": owner})

            response["owner"] = "c" * 32
            docker.return_value = json.dumps(response).encode()
            with self.assertRaises(deployment.Refused):
                runner.status(root, record)

    def test_running_status_omits_unexpected_control_response_fields(self):
        owner = "a" * 32
        record = {"owner": owner, "runner": "b" * 64}
        expected = {"owner": owner, "state": "failed", "name": "fixture", "qualification": False,
                    "processes": [{"pid": 42, "executable": "git", "state": "exited"}],
                    "liveProcesses": 0, "gitReady": False, "failureStage": "git-start",
                    "failureKind": "unexpected"}
        response = dict(expected, childOutput="untrusted child output", errorText="untrusted error text")
        with patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                patch.object(deployment, "docker", return_value=json.dumps(response).encode()):
            self.assertEqual(runner.status(Path("/fixture"), record), expected)


class RunnerTests(unittest.TestCase):
    setUp = DeploymentTests.setUp
    tearDown = DeploymentTests.tearDown

    @contextlib.contextmanager
    def source_fixture(self, daemon=None):
        source = self.root / ("source-input-" + uuid.uuid4().hex)
        source.mkdir(mode=0o700)
        paths = sorted(["go.work.sum", "rust-toolchain.toml", "gitstore-api/go.mod",
                        "tests/integration/go.mod", "tests/integration/go.sum",
                        "tests/integration/capabilities_discovery_test.go",
                        "tests/integration/internal/await/await.go",
                        "shared/secretmaterial/go.mod", *runner.TOOLS])
        for relative in paths:
            path = source / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text('[toolchain]\nchannel="1.99.1"\n' if relative == "rust-toolchain.toml" else "dirty fixture source")
        with patch.object(deployment, "REPO", source), patch.object(runner, "source_paths", return_value=paths), \
                patch.object(deployment, "command", return_value=b"1" * 40):
            prepared = runner.prepare(source / ".gitstore" / "fresh-owned", daemon=daemon)
            yield source, Path(prepared["root"]), prepared

    def test_dirty_source_is_sealed_without_clean_checkout_assumption(self):
        with self.source_fixture() as (source, root, record):
            before = (source / "go.work.sum").read_bytes()
            _, manifest = runner.snapshot(root, record)
            self.assertTrue(manifest["workingTreeSnapshot"])
            self.assertEqual((root / "image-context/source/go.work.sum").read_bytes(), before)
            self.assertEqual((source / "go.work.sum").read_bytes(), before)
            (source / "go.work.sum").write_text("intervening user change")
            with self.assertRaises(deployment.Refused):
                runner.snapshot(root, record)
            self.assertEqual((source / "go.work.sum").read_text(), "intervening user change")

    def test_actual_working_tree_snapshot_preserves_user_checksum_without_docker(self):
        owner = uuid.uuid4().hex
        root = self.root.parent / ("isolated-snapshot-test-" + owner)
        self.assertFalse(root.exists())
        checksum = (deployment.REPO / "go.work.sum").read_bytes()
        try:
            with patch.object(runner.uuid, "uuid4", return_value=uuid.UUID(hex=owner)), \
                    patch.object(deployment, "docker") as docker:
                record = runner.prepare(root)
                source, manifest = runner.snapshot(root, record)
            docker.assert_not_called()
            self.assertTrue(manifest["workingTreeSnapshot"])
            self.assertEqual((deployment.REPO / "go.work.sum").read_bytes(), checksum)
            self.assertEqual((root / "image-context/source/go.work.sum").read_bytes(), checksum)
            members = {item["path"] for item in manifest["files"]}
            self.assertTrue({
                "tests/integration/go.mod",
                "tests/integration/go.sum",
                "tests/integration/capabilities_discovery_test.go",
                "tests/integration/internal/await/await.go",
                "shared/secretmaterial/go.mod",
            }.issubset(members))
            self.assertTrue(any(path.startswith("tests/integration/") and path.endswith("_test.go")
                                for path in members))
            tracked = deployment.command([
                "git", "-C", str(deployment.REPO), "ls-files", "-z", "--",
                "tests/integration", "shared/secretmaterial",
            ]).decode().split("\0")
            expected = {path for path in tracked if path}
            integration = [item for item in manifest["files"]
                           if item["path"].startswith(("tests/integration/", "shared/secretmaterial/"))]
            self.assertEqual({item["path"] for item in integration}, expected)
            self.assertTrue(any(Path(path).parent == Path("tests/integration") and path.endswith(".go")
                                for path in expected))
            self.assertTrue(any(path.startswith("shared/secretmaterial/") and path.endswith(".go")
                                for path in expected))
            for item in integration:
                self.assertEqual(item, runner.entry(deployment.REPO, item["path"])[0])
                self.assertEqual(item, runner.entry(source, item["path"])[0])
            expected_digest = hashlib.sha256(json.dumps(
                integration, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
            artifacts = self.root / "artifacts"
            artifacts.mkdir()
            header = bytearray(64)
            header[:6] = b"\x7fELF\x02\x01"
            header[18:20] = (183).to_bytes(2, "little")
            for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT):
                (artifacts / role).write_bytes(header + role.encode())
            (artifacts / "go-toolchain").write_text("go version go1.27.2 linux/arm64")
            (artifacts / "rust-toolchain").write_text("rustc 1.99.1")
            runner.seal(source, artifacts)
            proof = json.loads((artifacts / "attestation.json").read_bytes())
            self.assertEqual(proof["integrationSourceSHA256"], expected_digest)
            for relative in (
                "tests/integration/go.mod", "tests/integration/go.sum",
                "tests/integration/capabilities_discovery_test.go",
                "tests/integration/internal/await/await.go",
                "shared/secretmaterial/go.mod", "shared/secretmaterial/credentials.go",
            ):
                with self.subTest(path=relative):
                    target = source / relative
                    original = target.read_bytes()
                    try:
                        target.write_bytes(original + b"\nmutation\n")
                        with self.assertRaisesRegex(deployment.Refused, "source bytes differ from sealed snapshot"):
                            runner.snapshot(root, record)
                    finally:
                        target.write_bytes(original)
            runner.snapshot(root, record)
        finally:
            if root.exists():
                loaded = deployment.load(root)
                self.assertEqual(loaded["owner"], owner)
                self.assertFalse(root.is_symlink())
                shutil.rmtree(root)

    def test_snapshot_tampering_prevents_docker_build(self):
        with self.source_fixture() as (_, root, record):
            (root / "image-context/source/go.work.sum").write_text("tampered")
            with patch.object(deployment, "docker") as docker:
                with self.assertRaises(deployment.Refused):
                    runner.build(root, record, "api-builder", "git-builder", "runtime")
            docker.assert_not_called()

    def test_exact_snapshot_rejects_added_removed_directory_symlink_and_special_inputs(self):
        mutations = ("added-file", "empty-directory", "missing-file", "added-symlink", "fifo", "parent-symlink",
                     "context-symlink")
        for mutation in mutations:
            with self.subTest(mutation=mutation), self.source_fixture() as (_, root, record):
                source = root / "image-context/source"
                if mutation == "added-file":
                    (source / "gitstore-api/unmanifested.go").write_text("untrusted build input")
                elif mutation == "empty-directory":
                    (source / "unexpected-directory").mkdir()
                elif mutation == "missing-file":
                    (source / "go.work.sum").unlink()
                elif mutation == "added-symlink":
                    (source / "unmanifested-link").symlink_to("/outside-unread-fixture")
                elif mutation == "fifo":
                    (source / "go.work.sum").unlink()
                    os.mkfifo(source / "go.work.sum")
                elif mutation == "parent-symlink":
                    (source / "gitstore-api").rename(source / "held-directory")
                    (source / "gitstore-api").symlink_to("held-directory", target_is_directory=True)
                else:
                    (root / "image-context").rename(root / "held-context")
                    (root / "image-context").symlink_to("held-context", target_is_directory=True)
                with patch.object(deployment, "docker") as docker:
                    with self.assertRaises((deployment.Refused, OSError)):
                        runner.build(root, record, "api-builder", "git-builder", "runtime")
                docker.assert_not_called()

    def test_verified_manifest_symlink_is_preserved_without_following_into_archive(self):
        source = self.root / "symlink-snapshot"
        source.mkdir()
        (source / "target").write_bytes(b"verified target")
        (source / "link").symlink_to("target")
        files = [runner.entry(source, name)[0] for name in ("link", "target")]
        manifest = {"files": files, "sourceSHA256": runner.manifest_hash(files)}
        (source / ".isolated-source.json").write_text(json.dumps(manifest))
        with tarfile.open(fileobj=io.BytesIO(runner.build_archive(source, manifest))) as bundle:
            self.assertTrue(bundle.getmember("source/link").issym())
            self.assertEqual(bundle.getmember("source/link").linkname, "target")
            self.assertEqual(bundle.extractfile("source/target").read(), b"verified target")
            self.assertEqual(set(bundle.getnames()), {"source/link", "source/target", "source/.isolated-source.json"})

    def test_mutation_during_archive_capture_is_rejected_before_docker(self):
        with self.source_fixture() as (_, root, record):
            original = runner.entry
            write_archive = runner.write_build_archive
            reads = 0
            changed = False
            def entry(directory, relative):
                nonlocal reads, changed
                result = original(directory, relative)
                if relative == "go.work.sum":
                    reads += 1
                    if reads == 2:
                        changed = True
                        (directory / relative).write_text("changed during capture")
                return result
            def capture(source, manifest, output):
                with patch.object(runner, "entry", side_effect=entry):
                    return write_archive(source, manifest, output)
            with patch.object(runner, "write_build_archive", side_effect=capture), \
                    patch.object(deployment, "docker") as docker:
                with self.assertRaisesRegex(deployment.Refused, "source bytes differ from sealed snapshot"):
                    runner.build(root, record, "api-builder", "git-builder", "runtime")
            self.assertTrue(changed)
            docker.assert_not_called()

    def test_build_time_mutation_cannot_change_verified_stdin_context_or_publish_attestation(self):
        with self.source_fixture() as (_, root, record):
            source, _ = runner.snapshot(root, record)
            before = (source / "docker/isolated-runner.Dockerfile").read_bytes()
            archives = []
            def docker(_root, *args, **kwargs):
                self.assertEqual(args[0], "build")
                self.assertEqual(args[-1], "-")
                self.assertEqual(args[args.index("--file") + 1], "source/docker/isolated-runner.Dockerfile")
                archives.append(kwargs["data"].read())
                (source / "docker/isolated-runner.Dockerfile").write_text("post-capture replacement")
                (source / "gitstore-api/unmanifested.go").write_text("post-capture extra")
                deployment.private_write(Path(args[args.index("--iidfile") + 1]), "sha256:" + "d" * 64)
                return b""
            with patch.object(runner, "cached_image", return_value={"Id": "sha256:" + "a" * 64,
                                                                   "Architecture": "arm64"}), \
                    patch.object(deployment, "docker", side_effect=docker):
                with self.assertRaises(deployment.Refused):
                    runner.build(root, record, "api-builder", "git-builder", "runtime")
            self.assertEqual(len(archives), 1)
            with tarfile.open(fileobj=io.BytesIO(archives[0])) as bundle:
                self.assertEqual(bundle.extractfile("source/docker/isolated-runner.Dockerfile").read(), before)
                self.assertNotIn("source/gitstore-api/unmanifested.go", bundle.getnames())
            self.assertNotIn("attestation", record)

    def test_sealed_build_input_is_unlinked_readonly_and_independent_of_mutable_source(self):
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            before = (source / "go.work.sum").read_bytes()
            with runner.sealed_build_input(root, source, manifest) as stream:
                self.assertEqual(os.fstat(stream.fileno()).st_nlink, 0)
                self.assertFalse(list(root.glob("build-input-*.tar")))
                with self.assertRaises(OSError):
                    os.write(stream.fileno(), b"untrusted")
                (source / "go.work.sum").write_bytes(b"post-seal mutation")
                with tarfile.open(fileobj=stream, mode="r:") as archive:
                    self.assertEqual(archive.extractfile("source/go.work.sum").read(), before)
            with self.assertRaises(deployment.Refused):
                runner.snapshot(root, record)
            self.assertTrue(stream.closed)

    def test_failed_build_input_write_size_and_seal_remove_only_owned_temporary_tar(self):
        for failure in ("write", "size", "seal", "verification"):
            with self.subTest(failure=failure), self.source_fixture() as (_, root, record):
                source, manifest = runner.snapshot(root, record)
                def partial_write(_source, _manifest, output):
                    output.write(b"partial owned archive")
                    raise deployment.Refused("synthetic write failure")
                original_verify = runner.verify_source
                calls = 0
                def fail_final_verification(*args, **kwargs):
                    nonlocal calls
                    calls += 1
                    if calls == 2:
                        raise deployment.Refused("synthetic final verification failure")
                    return original_verify(*args, **kwargs)
                with contextlib.ExitStack() as stack:
                    if failure == "write":
                        stack.enter_context(patch.object(runner, "write_build_archive", side_effect=partial_write))
                    elif failure == "size":
                        stack.enter_context(patch.object(runner, "BUILD_CONTEXT_BYTES_LIMIT", 512))
                    elif failure == "seal":
                        stack.enter_context(patch.object(runner.os, "fchmod", side_effect=OSError("synthetic seal failure")))
                    else:
                        stack.enter_context(patch.object(runner, "verify_source", side_effect=fail_final_verification))
                    with self.assertRaises((deployment.Refused, OSError)):
                        with runner.sealed_build_input(root, source, manifest):
                            self.fail("failed archive must not be supplied to a consumer")
                self.assertFalse(list(root.glob("build-input-*.tar")))

    def test_failed_build_input_replaced_path_is_retained_without_deleting_replacement(self):
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            replacement = []
            def replace_partial_archive(_source, _manifest, output):
                output.write(b"original")
                path = next(root.glob("build-input-*.tar"))
                path.rename(root / "held-owned-tar")
                path.write_bytes(b"externally replaced")
                replacement.append(path)
                raise deployment.Refused("synthetic write failure")
            with patch.object(runner, "write_build_archive", side_effect=replace_partial_archive), \
                    patch.object(runner.os, "unlink") as unlink, \
                    self.assertRaisesRegex(deployment.Refused, "cleanup identity changed"):
                with runner.sealed_build_input(root, source, manifest):
                    self.fail("replaced input must not be supplied")
            unlink.assert_not_called()
            self.assertEqual(replacement[0].read_bytes(), b"externally replaced")
            self.assertEqual((root / "held-owned-tar").read_bytes(), b"original")

    def test_build_input_cleanup_unlink_failure_is_surfaced_once_and_retains_tar(self):
        for write_failed in (False, True):
            for failure, error_type, message in (
                    (PermissionError("private-path"), PermissionError, "cleanup permission denied"),
                    (OSError("private-path"), deployment.Refused, "cleanup failed")):
                with self.subTest(write_failed=write_failed, failure=error_type), \
                        self.source_fixture() as (_, root, record):
                    source, manifest = runner.snapshot(root, record)
                    def partial_write(_source, _manifest, output):
                        output.write(b"partial")
                        raise deployment.Refused("original write failed")
                    with contextlib.ExitStack() as stack:
                        if write_failed:
                            stack.enter_context(patch.object(runner, "write_build_archive", side_effect=partial_write))
                        unlink = stack.enter_context(patch.object(runner.os, "unlink", side_effect=failure))
                        with self.assertRaisesRegex(error_type, message) as error:
                            with runner.sealed_build_input(root, source, manifest):
                                self.fail("failed unlink must not be supplied")
                    self.assertEqual(unlink.call_count, 1)
                    self.assertNotIn("private-path", str(error.exception))
                    self.assertEqual(len(list(root.glob("build-input-*.tar"))), 1)

    def test_build_context_bound_includes_tar_padding_and_never_writes_past_limit(self):
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            reference = runner.build_archive(source, manifest)
            with patch.object(runner, "BUILD_CONTEXT_BYTES_LIMIT", len(reference)):
                self.assertEqual(runner.build_archive(source, manifest), reference)
            output = io.BytesIO()
            with patch.object(runner, "BUILD_CONTEXT_BYTES_LIMIT", len(reference) - 1), \
                    self.assertRaisesRegex(deployment.Refused, "build context exceeds bound"):
                runner.write_build_archive(source, manifest, output)
            self.assertLessEqual(output.tell(), len(reference) - 1)

    def test_source_manifest_file_count_and_private_size_bounds(self):
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            with patch.object(runner, "SOURCE_FILES_LIMIT", len(manifest["files"])):
                runner.verify_source(source, manifest)
            with patch.object(runner, "SOURCE_FILES_LIMIT", len(manifest["files"]) - 1), \
                    self.assertRaisesRegex(deployment.Refused, "invalid source manifest topology"):
                runner.verify_source(source, manifest)
            path = source / ".isolated-source.json"
            size = len(path.read_bytes())
            with patch.object(runner, "MANIFEST_BYTES_LIMIT", size):
                self.assertEqual(len(runner.read_private(path)), size)
            with patch.object(runner, "MANIFEST_BYTES_LIMIT", size - 1), \
                    self.assertRaisesRegex(deployment.Refused, "private fixture file exceeds bound"):
                runner.read_private(path)

    def test_command_passes_sealed_descriptor_as_stdin_without_materializing_input(self):
        command = deployment.command
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            with runner.sealed_build_input(root, source, manifest) as stream, \
                    patch.object(deployment.subprocess, "run", return_value=subprocess.CompletedProcess(
                        [], 0, b"ok", b"")) as run:
                self.assertEqual(command(["fixture-command"], data=stream), b"ok")
                self.assertIs(run.call_args.kwargs["stdin"], stream)
                self.assertNotIn("input", run.call_args.kwargs)

    def test_real_subprocess_consumes_unlinked_verified_build_descriptor(self):
        command = deployment.command
        with self.source_fixture() as (_, root, record):
            source, manifest = runner.snapshot(root, record)
            reference = runner.build_archive(source, manifest)
            with runner.sealed_build_input(root, source, manifest) as stream:
                result = command([sys.executable, "-c",
                                  "import hashlib,sys; print(hashlib.file_digest(sys.stdin.buffer, 'sha256').hexdigest())"],
                                 data=stream, env={"PATH": os.defpath, "HOME": str(root)}, timeout=30)
            self.assertEqual(result.strip().decode(), hashlib.sha256(reference).hexdigest())

    def test_build_pins_cached_ids_and_exports_source_matched_attestation_without_starting(self):
        with self.source_fixture() as (_, root, record):
            references = {"api-builder": "a", "git-builder": "b", "runtime": "c"}
            _, manifest = runner.snapshot(root, record)
            integration_source_hash = runner.manifest_hash([
                item for item in manifest["files"]
                if item["path"].startswith(("tests/integration/", "shared/secretmaterial/"))])
            proof = {"schemaVersion": 1, "workingTreeSnapshot": True, "profiled": False,
                     "sourceSHA256": record["sourceSHA256"], "sourceRevision": "1" * 40,
                     "integrationSourceSHA256": integration_source_hash,
                     "artifacts": {role: {"sha256": "f" * 64, "bytes": 64, "architecture": "arm64",
                                  "buildKind": ("repository-owned-rbac" if role == "api"
                                                else "repository-owned-integration"
                                                if role == runner.CAPABILITIES_TEST_ARTIFACT
                                                else "repository-release")}
                                   for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT)}}
            archive = io.BytesIO()
            with tarfile.open(fileobj=archive, mode="w") as bundle:
                data = json.dumps(proof).encode()
                member = tarfile.TarInfo("attestation.json")
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))
            calls = []
            def docker(_root, *args, **kwargs):
                calls.append((args, kwargs))
                if args[0] == "build":
                    deployment.private_write(Path(args[args.index("--iidfile") + 1]), "sha256:" + "d" * 64)
                if args[:2] == ("container", "create"):
                    return b"e" * 64
                if args[0] == "cp":
                    return archive.getvalue()
                return b""
            with patch.object(runner, "cached_image", side_effect=lambda _root, ref: {
                    "Id": "sha256:" + references[ref] * 64, "Architecture": "arm64"}), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": False}}), \
                    patch.object(runner, "docker_attestation_archive", return_value=archive.getvalue()), \
                    patch.object(deployment, "docker", side_effect=docker):
                runner.build(root, record, *references)
            arguments, options = calls[0]
            self.assertTrue(options["offline_build"])
            self.assertIn("--network=none", arguments)
            self.assertIn("--pull=false", arguments)
            for letter, role in (("a", "API_BUILDER_IMAGE"), ("b", "GIT_BUILDER_IMAGE"), ("c", "RUNNER_BASE_IMAGE")):
                self.assertIn(role + "=sha256:" + letter * 64, arguments)
            self.assertFalse(any("start" in arguments or "--force" in arguments for arguments, _ in calls))
            self.assertEqual(record["attestation"], proof)
            self.assertIsNone(record["export"])

    def test_start_binds_image_attestation_before_runtime_creation(self):
        for scenario in ("matching", "different-image-proof", "tampered-source", "missing-proof",
                         "lost-create-response", "different-image-id", "different-source-label"):
            with self.subTest(scenario=scenario), self.source_fixture() as (_, root, record):
                _, manifest = runner.snapshot(root, record)
                proof = {"schemaVersion": 1, "workingTreeSnapshot": True, "profiled": False,
                         "sourceSHA256": record["sourceSHA256"], "sourceRevision": manifest["sourceRevision"],
                         "integrationSourceSHA256": runner.manifest_hash([
                             item for item in manifest["files"]
                             if item["path"].startswith(("tests/integration/", "shared/secretmaterial/"))]),
                         "artifacts": {role: {"sha256": "f" * 64, "bytes": 64, "architecture": "arm64",
                                              "buildKind": ("repository-owned-rbac" if role == "api"
                                                            else "repository-owned-integration"
                                                            if role == runner.CAPABILITIES_TEST_ARTIFACT
                                                            else "repository-release")}
                                       for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT)}}
                record["runnerImage"] = "sha256:" + "d" * 64
                record["attestation"] = copy.deepcopy(proof)
                old_id, export_id = "a" * 64, "e" * 64
                record["creationIntents"] = {"export": {"state": "removed", "id": old_id}}
                if scenario == "different-image-proof":
                    proof["artifacts"]["git"]["sha256"] = "1" * 64
                if scenario == "tampered-source":
                    proof["sourceSHA256"] = "0" * 64
                archive = io.BytesIO()
                with tarfile.open(fileobj=archive, mode="w") as bundle:
                    data = json.dumps(proof).encode()
                    member = tarfile.TarInfo("attestation.json")
                    member.size = len(data)
                    bundle.addfile(member, io.BytesIO(data))
                calls, items = [], {}

                def docker(_root, *args, **kwargs):
                    calls.append(args)
                    if args[:2] == ("container", "ls"):
                        return b""
                    if args[:2] == ("container", "create"):
                        labels = dict(args[i + 1].split("=", 1) for i, value in enumerate(args)
                                      if value == "--label")
                        labels[runner.SOURCE_LABEL] = record["sourceSHA256"]
                        items[export_id] = {"Id": export_id, "Image": record["runnerImage"],
                                            "Name": "/" + record["name"] + "-export",
                                            "Config": {"Labels": labels, "Cmd": []},
                                            "State": {"Running": False},
                                            "HostConfig": {"NetworkMode": "none", "ReadonlyRootfs": True},
                                            "Mounts": [], "NetworkSettings": {"Networks": {}}}
                        if scenario == "lost-create-response":
                            raise deployment.Refused("synthetic lost response")
                        return export_id.encode()
                    if args[:2] == ("container", "inspect"):
                        return json.dumps([items[args[2]]]).encode()
                    if args[0] == "cp":
                        if scenario == "missing-proof":
                            raise deployment.Refused("missing attestation")
                        return archive.getvalue()
                    if args[:2] == ("container", "rm"):
                        del items[args[2]]
                        return b""
                    raise AssertionError(args)

                image = {"Id": record["runnerImage"], "Architecture": "arm64",
                         "Config": {"Labels": {runner.SOURCE_LABEL: record["sourceSHA256"]}}}
                if scenario == "different-image-id":
                    image["Id"] = "sha256:" + "f" * 64
                if scenario == "different-source-label":
                    image["Config"]["Labels"][runner.SOURCE_LABEL] = "0" * 64

                def create_owned(_root, _record, key, *args):
                    if key == "volume":
                        raise RuntimeError("binding passed")
                    return original_create(_root, _record, key, *args)

                original_create = deployment.create_owned
                with patch.object(deployment, "docker", side_effect=docker), \
                        patch.object(runner, "docker_attestation_archive",
                                     side_effect=lambda root, identifier: docker(root, "cp", identifier)), \
                        patch.object(deployment, "create_owned", side_effect=create_owned), \
                        patch.object(runner, "cached_image", return_value=image):
                    if scenario == "matching":
                        with self.assertRaisesRegex(RuntimeError, "binding passed"):
                            runner.start(root, record, "scylla")
                        self.assertIsNone(record["export"])
                        self.assertEqual(record["creationIntents"]["export"]["state"], "removed")
                        self.assertIn(("container", "rm", export_id), calls)
                    else:
                        with self.assertRaises(deployment.Refused):
                            runner.start(root, record, "scylla")
                        self.assertNotIn(("container", "rm", export_id), calls)
                        self.assertEqual(record["creationIntents"]["export"]["state"],
                                         "pending" if scenario == "lost-create-response" else
                                         "removed" if scenario in ("different-image-id", "different-source-label")
                                         else "recorded")
                self.assertFalse(any(args[:2] == ("container", "start") for args in calls))
                creates = [args for args in calls if args[:2] == ("container", "create")]
                if scenario in ("different-image-id", "different-source-label"):
                    self.assertFalse(creates)
                    continue
                self.assertEqual(len(creates), 1)
                self.assertEqual(creates[0][creates[0].index("--name") + 1], record["name"] + "-export")
                self.assertEqual(creates[0][creates[0].index("--network") + 1], "none")

    def test_offline_builder_disables_frontend_resolution_without_operator_environment(self):
        self.record["daemon"] = {"host": "unix:///fresh-fixture.sock", "id": "verified-fixture-daemon"}
        deployment.save(self.root, self.record)
        with patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                patch.object(deployment, "command", side_effect=[b"verified-fixture-daemon", b""]) as command:
            deployment.docker(self.root, "build", offline_build=True)
        self.assertEqual(command.call_args.kwargs["env"]["DOCKER_BUILDKIT"], "0")
        self.assertEqual(command.call_args.kwargs["timeout"], 1800)
        self.assertEqual(command.call_args.args[0][:3], ["docker", "--config", str(self.root / "docker")])

    def test_prepare_records_explicit_desktop_endpoint_without_docker_or_context_reads(self):
        endpoint = self.root / "prepared.sock"
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(str(endpoint.relative_to(deployment.REPO)))
            daemon = {"host": "unix://" + str(endpoint), "id": "selected-desktop-id"}
            with patch.object(deployment, "docker") as docker, \
                    self.source_fixture(daemon=daemon) as (_, root, record):
                self.assertEqual(deployment.load(root)["daemon"], daemon)
                self.assertEqual(record["daemon"], daemon)
                self.assertEqual((root / "daemon.sock").stat().st_ino, endpoint.stat().st_ino)
        docker.assert_not_called()

    def test_missing_daemon_never_falls_back_to_default_or_ambient_context(self):
        with patch.dict(os.environ, {"DOCKER_HOST": "unix:///other.sock", "DOCKER_CONTEXT": "other"}), \
                patch.object(deployment, "command") as command, patch.object(deployment, "pinned_socket_identity") as socket:
            with self.assertRaises(deployment.Refused):
                deployment.docker(self.root, "container", "start", "a" * 64)
        command.assert_not_called()
        socket.assert_not_called()

    def test_missing_cached_image_reports_only_the_requested_reference_without_pulling(self):
        self.record["daemon"] = {"host": "unix:///fresh-fixture.sock", "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        reference = "golang:1.27.2-alpine3.23"
        for prefix in ("Error response from daemon: ", "Error: "):
            with self.subTest(prefix=prefix), \
                    patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                    patch.object(deployment.subprocess, "run", side_effect=[
                        subprocess.CompletedProcess([], 0, b"expected-daemon", b""),
                        subprocess.CompletedProcess([], 1, b"[]", (prefix + "No such image: " + reference).encode())
                    ]) as run:
                with self.assertRaisesRegex(deployment.MissingCachedImage, re.escape(reference)) as error:
                    runner.cached_image(self.root, reference)
                self.assertIn("no pull attempted", str(error.exception))
                self.assertEqual(run.call_count, 2)
                self.assertEqual(run.call_args.args[0][-3:], ["image", "inspect", reference])

    def test_cached_image_daemon_permission_and_unrecognized_errors_are_not_missing_images(self):
        self.record["daemon"] = {"host": "unix:///fresh-fixture.sock", "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        reference = "golang:1.27.2-alpine3.23"
        cases = [
            ([subprocess.CompletedProcess([], 1, b"", b"Error: No such image: " + reference.encode())], deployment.Refused),
            ([subprocess.CompletedProcess([], 0, b"wrong-daemon", b"")], deployment.Refused),
            ([subprocess.CompletedProcess([], 0, b"expected-daemon", b""),
              subprocess.CompletedProcess([], 1, b"", b"permission denied; secret-token")], PermissionError),
            ([subprocess.CompletedProcess([], 0, b"expected-daemon", b""),
              subprocess.CompletedProcess([], 1, b"", b"cannot connect; secret-token")], deployment.Refused),
            ([subprocess.CompletedProcess([], 0, b"expected-daemon", b""),
              subprocess.CompletedProcess([], 1, b"", b"Error: No such image: " + reference.encode() + b"\nsecret-token")],
             deployment.Refused),
        ]
        for results, expected in cases:
            with self.subTest(error=results[-1].stderr), \
                    patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                    patch.object(deployment.subprocess, "run", side_effect=results) as run:
                with self.assertRaises(expected) as error:
                    runner.cached_image(self.root, reference)
                self.assertNotIsInstance(error.exception, deployment.MissingCachedImage)
                self.assertNotIn("secret-token", str(error.exception))
                self.assertEqual(run.call_count, len(results))

    def test_daemon_identity_change_or_permission_denial_prevents_requested_operation(self):
        self.record["daemon"] = {"host": "unix:///fresh-fixture.sock", "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        for failure in (b"wrong-daemon", PermissionError("synthetic endpoint denial")):
            with self.subTest(failure=type(failure).__name__), \
                    patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                    patch.object(deployment, "command", side_effect=[failure]) as command:
                with self.assertRaises(PermissionError if isinstance(failure, Exception) else deployment.Refused):
                    deployment.docker(self.root, "container", "rm", "a" * 64)
                command.assert_called_once()
                self.assertEqual(command.call_args.args[0][-3:], ["info", "--format", "{{.ID}}"])

    def test_socket_replacement_prevents_requested_operation(self):
        self.record["daemon"] = {"host": "unix:///fresh-fixture.sock", "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        with patch.object(deployment, "pinned_socket_identity", side_effect=[(1, 2), (1, 3)]), \
                patch.object(deployment, "command", return_value=b"expected-daemon") as command:
            with self.assertRaises(deployment.Refused):
                deployment.docker(self.root, "container", "rm", "a" * 64)
        command.assert_called_once()

    def test_selected_endpoint_overrides_ambient_configuration_without_copying_credentials(self):
        host = "unix:///Users/test-owned/.docker/run/docker.sock"
        self.record["daemon"] = {"host": host, "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        with patch.dict(os.environ, {"DOCKER_HOST": "unix:///wrong.sock", "DOCKER_CONTEXT": "wrong",
                                    "DOCKER_CONFIG": "/unread-operator-config", "DOCKER_TLS_VERIFY": "1"}), \
                patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                patch.object(deployment, "command", side_effect=[b"expected-daemon", b"result"]) as command:
            self.assertEqual(deployment.docker(self.root, "image", "inspect", "explicit-image"), b"result")
        for call in command.call_args_list:
            self.assertEqual(call.args[0][:5], ["docker", "--config", str(self.root / "docker"),
                                              "--host", "unix://daemon.sock"])
            self.assertEqual(call.kwargs["cwd"], self.root)
            self.assertFalse(any(key.startswith("DOCKER_") for key in call.kwargs["env"]))

    @contextlib.contextmanager
    def fresh_socket_pin(self):
        endpoint = self.root / "public.sock"
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(str(endpoint.relative_to(deployment.REPO)))
            listener.listen(4)
            listener.settimeout(2)
            self.record["daemon"] = {"host": "unix://" + str(endpoint), "id": "expected-daemon"}
            deployment.save(self.root, self.record)
            deployment.pin_daemon(self.root, self.record)
            yield endpoint, listener

    def test_public_endpoint_replacement_between_check_and_action_keeps_original_daemon_reachable(self):
        with self.fresh_socket_pin() as (endpoint, original), socket.socket(socket.AF_UNIX) as replacement:
            targets = []
            changed = False
            def command(args, **kwargs):
                nonlocal changed
                self.assertEqual(args[args.index("--host") + 1], "unix://daemon.sock")
                self.assertEqual(kwargs["cwd"], self.root)
                with socket.socket(socket.AF_UNIX) as client:
                    client.connect(str((self.root / "daemon.sock").relative_to(deployment.REPO)))
                    connection, _ = original.accept()
                    connection.close()
                targets.append("original")
                if args[-3:] == ["info", "--format", "{{.ID}}"]:
                    if not changed:
                        pinned = deployment.pinned_socket_identity(self.root, self.record)
                        self.assertEqual((endpoint.stat().st_dev, endpoint.stat().st_ino), pinned)
                        endpoint.unlink()
                        replacement.bind(str(endpoint.relative_to(deployment.REPO)))
                        replacement.listen(4)
                        changed = True
                    return b"expected-daemon"
                return b"fresh-fixture-only"
            with patch.object(deployment, "command", side_effect=command):
                deployment.docker(self.root, "container", "create", "synthetic-only-image")
                deployment.docker(self.root, "container", "rm", "a" * 64)
            self.assertEqual(targets, ["original"] * 4)
            self.assertNotEqual(endpoint.stat().st_ino, (self.root / "daemon.sock").stat().st_ino)
            replacement.settimeout(0.02)
            with self.assertRaises(TimeoutError):
                replacement.accept()

    def test_dead_pinned_daemon_never_reconnects_to_replacement(self):
        with self.fresh_socket_pin() as (endpoint, original), socket.socket(socket.AF_UNIX) as replacement:
            original.close()
            self.assertEqual(endpoint.stat().st_ino, (self.root / "daemon.sock").stat().st_ino)
            endpoint.unlink()
            replacement.bind(str(endpoint.relative_to(deployment.REPO)))
            replacement.listen(4)
            def command(*args, **kwargs):
                with socket.socket(socket.AF_UNIX) as client:
                    client.connect(str((self.root / "daemon.sock").relative_to(deployment.REPO)))
            with patch.object(deployment, "command", side_effect=command):
                with self.assertRaises(ConnectionRefusedError):
                    deployment.docker(self.root, "container", "create", "synthetic-only-image")
            replacement.settimeout(0.02)
            with self.assertRaises(TimeoutError):
                replacement.accept()

    def test_unsupported_pin_fails_before_docker_without_fallback(self):
        endpoint = self.root / "public.sock"
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(str(endpoint.relative_to(deployment.REPO)))
            self.record["daemon"] = {"host": "unix://" + str(endpoint), "id": "expected-daemon"}
            for failure in (OSError(errno.EXDEV, "synthetic cross-device link"), PermissionError("synthetic denial")):
                with self.subTest(failure=type(failure).__name__), \
                        patch.object(deployment.os, "link", side_effect=failure), \
                        patch.object(deployment, "command") as command:
                    with self.assertRaises(type(failure)):
                        deployment.pin_daemon(self.root, self.record)
                    command.assert_not_called()
            self.assertFalse((self.root / "daemon.sock").exists())

    def test_existing_pin_is_never_replaced_or_removed(self):
        endpoint = self.root / "public.sock"
        existing = self.root / "daemon.sock"
        existing.write_bytes(b"pre-existing owned fixture sentinel")
        with socket.socket(socket.AF_UNIX) as listener:
            listener.bind(str(endpoint.relative_to(deployment.REPO)))
            self.record["daemon"] = {"host": "unix://" + str(endpoint), "id": "expected-daemon"}
            with self.assertRaises(FileExistsError):
                deployment.pin_daemon(self.root, self.record)
        self.assertEqual(existing.read_bytes(), b"pre-existing owned fixture sentinel")

    def test_missing_pin_never_uses_original_endpoint(self):
        self.record["daemon"] = {"host": "unix:///unread-original.sock", "id": "expected-daemon"}
        deployment.save(self.root, self.record)
        with patch.object(deployment, "command") as command:
            with self.assertRaises(deployment.Refused):
                deployment.docker(self.root, "image", "inspect", "synthetic-only-image")
        command.assert_not_called()

    @unittest.skipUnless(os.environ.get("ISOLATED_DEPLOYMENT_DOCKER"), "optional Docker CLI against Unix HTTP stubs")
    def test_actual_cli_reconnections_use_lifetime_pin_after_public_socket_replacement(self):
        endpoint = self.root / "public.sock"
        relative = str(endpoint.relative_to(deployment.REPO))
        (self.root / "docker").mkdir(mode=0o700)
        servers, threads, requests = [], [], []
        replaced = False
        test = self
        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass
            def do_HEAD(self):
                self.send_response(200)
                self.send_header("Api-Version", "1.45")
                self.send_header("Content-Length", "0")
                self.end_headers()
            def do_GET(self):
                nonlocal replaced
                requests.append((self.server.label, self.path))
                if self.path.endswith("/_ping"):
                    body = b"OK"
                elif self.path.endswith("/info"):
                    if self.server.label == "original" and not replaced:
                        test.assertEqual(endpoint.stat().st_ino, (test.root / "daemon.sock").stat().st_ino)
                        endpoint.unlink()
                        start("replacement", "different-daemon", "b")
                        replaced = True
                    body = json.dumps({"ID": self.server.identity}).encode()
                elif "/images/fresh-fixture-image/json" in self.path:
                    body = json.dumps({"Id": "sha256:" + self.server.image * 64}).encode()
                else:
                    self.send_error(404)
                    return
                self.send_response(200)
                self.send_header("Api-Version", "1.45")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
        def start(label, identity, image):
            server = socketserver.UnixStreamServer(relative, Handler)
            server.label, server.identity, server.image = label, identity, image
            servers.append(server)
            thread = threading.Thread(target=server.serve_forever)
            threads.append(thread)
            thread.start()
        try:
            start("original", "expected-daemon", "a")
            self.record["daemon"] = {"host": "unix://" + str(endpoint), "id": "expected-daemon"}
            deployment.save(self.root, self.record)
            deployment.pin_daemon(self.root, self.record)
            original_environment = deployment.environment
            with patch.object(deployment, "environment", side_effect=lambda root: {
                    **original_environment(root), "DOCKER_API_VERSION": "1.45"}):
                for _ in range(2):
                    value = deployment.docker(self.root, "image", "inspect", "fresh-fixture-image", "--format", "{{.Id}}")
                    self.assertEqual(value.strip(), ("sha256:" + "a" * 64).encode())
            self.assertTrue(replaced)
            self.assertTrue(requests)
            self.assertTrue(all(label == "original" for label, _ in requests))
            self.assertNotEqual(endpoint.stat().st_ino, (self.root / "daemon.sock").stat().st_ino)
        finally:
            for server in servers:
                server.shutdown()
            for thread in threads:
                thread.join(timeout=5)
                self.assertFalse(thread.is_alive())
            for server in servers:
                server.server_close()

    def test_remote_or_credential_bearing_daemon_endpoints_are_rejected(self):
        for host in ("tcp://localhost:2375", "ssh://actor@host", "unix://user:password@host/socket.sock",
                     "unix:///path/../socket.sock", "unix:///path/config.json"):
            with self.subTest(host=host), self.assertRaises(deployment.Refused):
                deployment.daemon_configuration(host, "expected-daemon")

    def test_regular_or_foreign_owned_endpoint_is_rejected_without_docker(self):
        path = self.root / "not-a-socket.sock"
        path.write_bytes(b"fixture-only")
        with self.assertRaises(deployment.Refused):
            deployment.socket_identity(path)
        with patch.object(Path, "stat", return_value=Mock(st_mode=0o140000, st_uid=os.getuid() + 10000)), \
                self.assertRaises(deployment.Refused):
            deployment.socket_identity(path)

    def test_source_symlink_escape_is_refused_without_reading_target(self):
        directory = self.root / "source-boundary"
        directory.mkdir()
        (directory / "escape").symlink_to("/outside-denied-resource")
        with self.assertRaises(deployment.Refused):
            runner.entry(directory, "escape")

    def test_preparation_never_adopts_existing_directory(self):
        with patch.object(runner, "source_paths") as paths:
            with self.assertRaises(FileExistsError):
                runner.prepare(self.root)
        paths.assert_not_called()

    def test_host_binaries_are_not_accepted_as_linux_artifacts(self):
        file = self.root / "darwin-program"
        file.write_bytes(b"\xcf\xfa\xed\xfe" + b"\0" * 60)
        with self.assertRaises(deployment.Refused):
            runner.elf_architecture(file)

    def test_artifact_sealing_binds_bytes_platform_and_dirty_source(self):
        source = self.root / "sealed"
        source.mkdir()
        source_paths = [
            "input",
            "tests/integration/go.mod",
            "tests/integration/go.sum",
            "tests/integration/capabilities_discovery_test.go",
            "tests/integration/internal/await/await.go",
            "shared/secretmaterial/go.mod",
        ]
        for path in source_paths:
            target = source / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("source bytes")
        entries = [runner.entry(source, path)[0] for path in sorted(source_paths)]
        manifest = {"sourceSHA256": runner.manifest_hash(entries), "sourceRevision": "1" * 40, "files": entries}
        (source / ".isolated-source.json").write_text(json.dumps(manifest))
        artifacts = self.root / "artifacts"
        artifacts.mkdir()
        header = bytearray(64)
        header[:6] = b"\x7fELF\x02\x01"
        header[18:20] = (183).to_bytes(2, "little")
        for role in ("api", "cli", "git"):
            (artifacts / role).write_bytes(header + role.encode())
        (artifacts / runner.CAPABILITIES_TEST_ARTIFACT).write_bytes(header + b"integration")
        (artifacts / "go-toolchain").write_text("go version go1.27.2 linux/arm64")
        (artifacts / "rust-toolchain").write_text("rustc 1.99.1")
        runner.seal(source, artifacts)
        document = json.loads((artifacts / "attestation.json").read_text())
        self.assertTrue(document["workingTreeSnapshot"])
        self.assertEqual(document["sourceSHA256"], manifest["sourceSHA256"])
        self.assertEqual(document["artifacts"]["api"]["sha256"], deployment.digest(artifacts / "api"))
        self.assertEqual(document["artifacts"]["git"]["architecture"], "arm64")
        self.assertEqual(document["integrationSourceSHA256"],
                         runner.manifest_hash([item for item in entries
                                               if item["path"].startswith(("tests/integration/",
                                                                          "shared/secretmaterial/"))]))

    def runtime_receipt(self):
        (self.root / "runtime").mkdir(mode=0o700)
        info = (self.root / "runtime").stat()
        record = dict(self.record, mode="linux-runner", state="prepared", runner="a" * 64, export=None,
                      runnerImage="sha256:" + "b" * 64, sourceSHA256="c" * 64, network="d" * 64,
                      runtimeStorage=[info.st_dev, info.st_ino], ports=list(range(20000, 20010)))
        item = {"Id": record["runner"], "Name": "/" + record["name"] + "-runtime",
                "Image": record["runnerImage"], "State": {"Running": True},
                "Config": {"User": str(os.getuid()) + ":" + str(os.getgid()),
                           "Labels": {deployment.LABEL: record["owner"], runner.ROLE_LABEL: "runtime",
                                      runner.SOURCE_LABEL: record["sourceSHA256"]}},
                "HostConfig": {"Privileged": False, "PidMode": "", "ReadonlyRootfs": True,
                               "NetworkMode": record["network"], "PortBindings": {},
                               "CapDrop": ["ALL"], "SecurityOpt": ["no-new-privileges"]},
                "Mounts": [{"Type": "bind", "RW": True, "Source": str(self.root / "runtime"),
                            "Destination": str(runner.IMAGE_ROOT / ".gitstore")}],
                "NetworkSettings": {"Networks": {"private": {"NetworkID": record["network"]}},
                                    "Ports": {}}}
        return record, item

    def test_runtime_inspection_proves_ids_confinement_storage_and_actual_ports(self):
        record, item = self.runtime_receipt()
        with patch.object(deployment, "docker", return_value=json.dumps([item]).encode()):
            self.assertEqual(runner.inspect_runner(self.root, record), item)
        mutations = [
            {"Image": "sha256:" + "e" * 64},
            {"Config": dict(item["Config"], User="0:0")},
            {"Config": dict(item["Config"], Labels={})},
            {"HostConfig": dict(item["HostConfig"], PidMode="host")},
            {"HostConfig": dict(item["HostConfig"], CapDrop=[])},
            {"HostConfig": dict(item["HostConfig"], Privileged=True)},
            {"Mounts": item["Mounts"] + [{"Type": "bind", "RW": True,
                                        "Source": "/var/run/docker.sock", "Destination": "/var/run/docker.sock"}]},
            {"NetworkSettings": dict(item["NetworkSettings"], Ports={"20002/tcp": []})},
            {"HostConfig": dict(item["HostConfig"], PortBindings={"20002/tcp": [{"HostIp": "0.0.0.0"}]})},
        ]
        for mutation in mutations:
            with self.subTest(mutation=mutation), \
                    patch.object(deployment, "docker", return_value=json.dumps([dict(item, **mutation)]).encode()):
                with self.assertRaises(deployment.Refused):
                    runner.inspect_runner(self.root, record)

    def test_invalid_runner_alias_never_contacts_docker(self):
        record = dict(self.record, runner="shared-runtime")
        with patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                runner.inspect_runner(self.root, record)
        docker.assert_not_called()

    @contextlib.contextmanager
    def host_start(self, incomplete=False):
        (self.root / "runtime").mkdir(mode=0o700)
        record = dict(self.record, mode="linux-runner", state="prepared", runner=None, network=None, export=None, volume=None,
                      runnerImage="sha256:" + "a" * 64, sourceSHA256="b" * 64, attestation={"test": True})
        manifest, proof = start_attestation(record)
        record["attestation"] = copy.deepcopy(proof)
        calls = []
        def docker(_root, *args, **kwargs):
            calls.append(args)
            if args[:2] == ("volume", "create"):
                return deployment.creation_name(record, "volume").encode()
            if args[:2] == ("container", "create"):
                if args[args.index("--name") + 1] == record["name"]:
                    self.assertNotIn("--publish", args)
                    return ("c" * 64).encode()
                self.assertNotIn("--privileged", args)
                self.assertIn("--read-only", args)
                return ("d" * 64).encode()
            return b""
        def network(_root, observed):
            observed["network"] = "e" * 64
            observed["state"] = "starting"
            deployment.save(self.root, observed)
        def control(_root, observed, method):
            child_root = self.root / "runtime" / ("runtime-" + record["owner"])
            child_root.mkdir(mode=0o700)
            for name in ("admin-token", "actor-token", "admin-password"):
                deployment.private_write(child_root / name, "test-only-identity-material")
            values = {key: str(runner.IMAGE_ROOT / ".gitstore" / child_root.name / name) for key, name in (
                ("RBAC_TEST_TOKEN_FILE", "admin-token"), ("RBAC_TEST_ACTOR_TOKEN_FILE", "actor-token"),
                ("DISCOVERY_TEST_PASSWORD_FILE", "admin-password"))}
            deployment.private_write(child_root / "test-environment.json", json.dumps(values))
            return {"owner": record["owner"], "state": "started-unqualified", "gitReady": True,
                    "processes": [{"pid": 100 + index, "executable": role, "state": "live"}
                                  for index, role in enumerate(["python", "git", "api", "api"][:1 if incomplete else 4])]}
        with patch.object(runner, "snapshot", return_value=(None, manifest)), \
                patch.object(runner, "export_attestation", return_value=proof), \
                patch.object(runner, "remove_export"), \
                patch.object(runner, "cached_image", return_value={"Id": record["runnerImage"],
                             "Architecture": "arm64",
                             "Config": {"Labels": {runner.SOURCE_LABEL: record["sourceSHA256"]}}}), \
                patch.object(deployment, "create_network", side_effect=network), \
                patch.object(deployment, "inspect_volume"), \
                patch.object(deployment, "inspect_container", return_value={"State": {"Running": True}}), \
                patch.object(deployment, "inspect_network"), \
                patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                patch.object(deployment, "docker", side_effect=docker), \
                patch.object(runner, "control", side_effect=control), \
                patch.object(deployment, "request") as request, \
                patch.object(deployment, "require_native_startup", side_effect=AssertionError("host native startup")), \
                patch.object(deployment.os, "kill") as kill, \
                patch.object(deployment.sys, "platform", "darwin"):
            yield record, calls, request, kill

    def test_macos_host_uses_only_owned_docker_without_publishing_ports(self):
        with self.host_start() as (record, calls, request, kill):
            runner.start(self.root, record, "cached-scylla")
            kill.assert_not_called()
            request.assert_not_called()
        self.assertEqual(record["state"], "started-unqualified")
        self.assertFalse((self.root / "test-environment.json").exists())
        datastore_create = next(call for call in calls if call[:2] == ("container", "create")
                                and call[call.index("--name") + 1] == record["name"])
        self.assertNotIn("--publish", datastore_create)
        self.assertNotIn("-p", datastore_create)
        self.assertIn("--mount", datastore_create)
        self.assertIn("type=volume,source=" + record["volume"] + ",target=/var/lib/scylla", datastore_create)
        self.assertIn("--memory=2G", datastore_create)
        runtime_create = next(call for call in calls if call[:2] == ("container", "create")
                              and call[call.index("--name") + 1].endswith("-runtime"))
        self.assertNotIn("--publish", runtime_create)
        self.assertTrue(all("--force" not in call and "prune" not in call for call in calls))

    def test_partial_native_topology_cannot_be_reported_as_ready_on_macos(self):
        with self.host_start(incomplete=True) as (record, _, request, _):
            with self.assertRaises(deployment.Refused):
                runner.start(self.root, record, "cached-scylla")
            request.assert_not_called()
        self.assertNotEqual(record["state"], "started-unqualified")

    def test_scylla_probes_use_the_owned_network_address(self):
        with self.host_start() as (record, calls, _, _):
            runner.start(self.root, record, "cached-scylla")
            runtime_input = json.loads((self.root / "runtime/input.json").read_text())
        cql_calls = [call for call in calls if call[:2] == ("container", "exec") and "cqlsh" in call]
        self.assertEqual(len(cql_calls), 2)
        for call in cql_calls:
            self.assertEqual(call[call.index("cqlsh") + 1], record["name"])
        self.assertEqual(cql_calls[0][-1], "DESCRIBE CLUSTER")
        self.assertTrue(cql_calls[1][-1].startswith("CREATE KEYSPACE "))
        self.assertEqual(runtime_input["scylla"], record["name"] + ":9042")
        deployment.private_write(self.root / "rpc-secret", "test-rpc-secret")
        deployment.private_write(self.root / "jwt-secret", "test-jwt-secret")
        for config in deployment.configuration(self.root, record, record["ports"], runtime_input["scylla"]):
            self.assertEqual(config["api"]["datastore"]["scylla"]["hosts"], [record["name"] + ":9042"])

    def test_internal_entrypoint_selects_runner_and_refuses_native_receipt(self):
        record = dict(self.record, mode="linux-runner")
        spec = Mock()
        with patch.object(deployment, "checked_root", return_value=self.root), \
                patch.object(deployment, "locked", return_value=contextlib.nullcontext(record)), \
                patch.object(deployment.importlib.util, "spec_from_file_location", return_value=spec), \
                patch.object(deployment.importlib.util, "module_from_spec", return_value=runner), \
                patch.dict(sys.modules, {deployment.__name__: deployment}), \
                patch.object(sys, "argv", ["isolated-deployment.py", "up", "--root", str(self.root),
                                           "--scylla-image", "cached"]), \
                patch.object(runner, "start") as runner_start, patch.object(deployment, "start") as native_start:
            deployment.main()
            runner_start.assert_called_once_with(self.root, record, "cached")
            record["mode"] = "native"
            with self.assertRaises(deployment.Refused):
                deployment.main()
            self.assertEqual(runner_start.call_count, 1)
            native_start.assert_not_called()

    def test_internal_scylla_inspection_rejects_host_port_bindings(self):
        record = dict(self.record, mode="linux-runner", container="a" * 64, network="b" * 64,
                      volume="owned-volume", image="sha256:" + "c" * 64)
        item = {"Id": record["container"], "Name": "/" + record["name"],
                "Config": {"Image": record["image"], "Labels": {deployment.LABEL: record["owner"]}},
                "State": {"Running": True}, "HostConfig": {"NetworkMode": record["network"], "PortBindings": {}},
                "Mounts": [{"Type": "volume", "Name": record["volume"], "Destination": "/var/lib/scylla"}],
                "NetworkSettings": {"Networks": {"owned": {"NetworkID": record["network"]}},
                                    "Ports": {"9042/tcp": None}}}
        self.assertTrue(deployment.container_owned(record, [item]))
        for field in ("configured", "actual"):
            altered = copy.deepcopy(item)
            binding = {"9042/tcp": [{"HostIp": "127.0.0.1", "HostPort": "29042"}]}
            if field == "configured":
                altered["HostConfig"]["PortBindings"] = binding
            else:
                altered["NetworkSettings"]["Ports"] = binding
            with self.subTest(field=field):
                self.assertFalse(deployment.container_owned(record, [altered]))

    def test_permission_denial_never_retries_or_removes_resources(self):
        record = dict(self.record, runner="a" * 64)
        with patch.object(runner, "inspect_runner", side_effect=PermissionError("test-only denial")), \
                patch.object(deployment, "docker") as docker:
            with self.assertRaises(PermissionError):
                runner.control(self.root, record, "status")
        docker.assert_not_called()

    def test_cleanup_refusal_keeps_datastore_network_and_storage_untouched(self):
        record = dict(self.record, runner="a" * 64, network="b" * 64, container="c" * 64, export=None)
        with patch.object(deployment, "inspect_network"), patch.object(deployment, "inspect_container"), \
                patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                patch.object(runner, "control", side_effect=[{"state": "stopping"}, {"state": "cleanup-refused"}]), \
                patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            with self.assertRaises(deployment.Refused):
                runner.stop(self.root, record, True)
        docker.assert_not_called()
        kill.assert_not_called()
        self.assertEqual(record["container"], "c" * 64)
        self.assertEqual(record["network"], "b" * 64)

    def test_exited_runtime_cleanup_never_uses_pids_force_or_prune(self):
        record = dict(self.record, runner="a" * 64, network="b" * 64, container="c" * 64, export=None)
        with patch.object(deployment, "inspect_network"), \
                patch.object(deployment, "inspect_container", return_value={"State": {"Running": False}}), \
                patch.object(runner, "inspect_runner", return_value={"State": {"Running": False}}), \
                patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            runner.stop(self.root, record, True)
        self.assertEqual([call.args[1:] for call in docker.call_args_list],
                         [("container", "rm", "a" * 64), ("container", "rm", "c" * 64), ("network", "rm", "b" * 64)])
        kill.assert_not_called()
        self.assertTrue((self.root / "owner").exists())

    def test_interrupted_startup_retries_busy_shutdown_until_acknowledged(self):
        record = dict(self.record, runner="a" * 64, network=None, container=None, export=None)
        live = [True]
        replies = iter(["busy", "busy", "stopping", "stopped"])
        def control(_root, _record, method, *, deadline=None, cleanup=False):
            state = next(replies)
            if state == "stopped":
                live[0] = False
            return {"state": state}
        with patch.object(runner, "recover_creations"), \
                patch.object(runner, "inspect_runner", side_effect=lambda *_, **__: {"State": {"Running": live[0]}}), \
                patch.object(runner, "control", side_effect=control) as requests, \
                patch.object(runner.time, "monotonic", return_value=0), \
                patch.object(runner.time, "sleep") as sleep, \
                patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            runner.stop(self.root, record, True)
        self.assertEqual([call.args[2] for call in requests.call_args_list],
                         ["shutdown", "shutdown", "shutdown", "status"])
        self.assertEqual([call.args[0] for call in sleep.call_args_list], [0.05, 0.1, 0.2, 0.2])
        self.assertEqual([call.args[1:] for call in docker.call_args_list], [("container", "rm", "a" * 64)])
        kill.assert_not_called()
        self.assertEqual(record["state"], "stopped")

    def test_busy_shutdown_deadline_preserves_resources_without_fallback(self):
        record = dict(self.record, runner="a" * 64, network="b" * 64, container="c" * 64, export=None)
        before = (self.root / "ownership.json").read_bytes()
        clock = [0.0]
        with patch.object(runner, "recover_creations"), \
                patch.object(deployment, "inspect_network"), patch.object(deployment, "inspect_container"), \
                patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                patch.object(runner, "control", return_value={"state": "busy"}) as control, \
                patch.object(runner.time, "monotonic", side_effect=lambda: clock[0]), \
                patch.object(runner.time, "sleep", side_effect=lambda delay: clock.__setitem__(0, clock[0] + delay)), \
                patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            with self.assertRaisesRegex(deployment.Refused, "deadline exceeded"):
                runner.stop(self.root, record, True)
        self.assertTrue(all(call.args[2] == "shutdown" for call in control.call_args_list))
        self.assertLess(control.call_count, 240)
        self.assertLessEqual(clock[0], 45)
        self.assertEqual((self.root / "ownership.json").read_bytes(), before)
        self.assertEqual((record["runner"], record["network"], record["container"]),
                         ("a" * 64, "b" * 64, "c" * 64))
        docker.assert_not_called()
        kill.assert_not_called()

    def test_shutdown_permission_denial_never_retries_or_removes(self):
        record = dict(self.record, runner="a" * 64, network=None, container=None, export=None)
        with patch.object(runner, "recover_creations"), \
                patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                patch.object(runner, "control", side_effect=PermissionError("fixture-only denial")) as control, \
                patch.object(deployment, "docker") as docker, patch.object(deployment.os, "kill") as kill:
            with self.assertRaises(PermissionError):
                runner.stop(self.root, record, True)
        control.assert_called_once()
        docker.assert_not_called()
        kill.assert_not_called()

    def test_shutdown_stalled_inspect_and_control_share_the_remaining_deadline(self):
        record, item = self.runtime_receipt()
        record["daemon"] = {"host": "unix:///fixture.sock", "id": "fixture-daemon"}
        before = (self.root / "ownership.json").read_bytes()
        for stalled in ("inspect", "control"):
            with self.subTest(stalled=stalled):
                clock, calls = [0.0], []
                def command(args, **kwargs):
                    timeout = kwargs["timeout"]
                    self.assertGreater(timeout, 0)
                    self.assertLessEqual(timeout, 45 - clock[0])
                    operation = "info" if "info" in args else "inspect" if "inspect" in args else "control"
                    calls.append((operation, timeout))
                    if operation == stalled:
                        clock[0] += timeout
                        raise subprocess.TimeoutExpired("fixture-only", timeout)
                    clock[0] += 1
                    return b"fixture-daemon" if operation == "info" else json.dumps([item]).encode()
                with patch.object(runner, "recover_creations"), patch.object(deployment, "inspect_network"), \
                        patch.object(deployment, "load", return_value=record), \
                        patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                        patch.object(deployment, "environment", return_value={}), \
                        patch.object(deployment, "command", side_effect=command), \
                        patch.object(runner.time, "monotonic", side_effect=lambda: clock[0]), \
                        patch.object(runner.time, "sleep") as sleep, \
                        patch.object(deployment.os, "kill") as kill, \
                        patch.object(deployment.os, "unlink") as unlink:
                    with self.assertRaisesRegex(deployment.Refused, "timed out; retain all resources"):
                        runner.stop(self.root, record, True)
                self.assertEqual(clock[0], 45)
                self.assertEqual(calls[-1], (stalled, 44 if stalled == "inspect" else 40))
                self.assertTrue(all(operation in ("info", "inspect", "control") for operation, _ in calls))
                self.assertEqual((self.root / "ownership.json").read_bytes(), before)
                self.assertEqual(record["runner"], "a" * 64)
                self.assertEqual(record["network"], "d" * 64)
                sleep.assert_not_called()
                kill.assert_not_called()
                unlink.assert_not_called()

    def test_daemon_identity_query_consumes_shared_deadline_before_inspection(self):
        record = dict(self.record, daemon={"host": "unix:///fixture.sock", "id": "fixture-daemon"})
        clock = [0.0]
        def command(args, **kwargs):
            self.assertIn("info", args)
            self.assertEqual(kwargs["timeout"], 0.5)
            clock[0] = 0.5
            return b"fixture-daemon"
        with patch.object(deployment, "load", return_value=record), \
                patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                patch.object(deployment, "environment", return_value={}), \
                patch.object(deployment, "command", side_effect=command) as commands, \
                patch.object(runner.time, "monotonic", side_effect=lambda: clock[0]):
            with self.assertRaisesRegex(deployment.Refused, "deadline exceeded; retain all resources"):
                deployment.docker(self.root, "container", "inspect", "a" * 64, deadline=0.5)
        commands.assert_called_once()

    def test_failed_child_pidfd_registration_is_rolled_back_only_after_reap(self):
        for failure in ("reaped", "wait-timeout", "terminate-denied"):
            with self.subTest(failure=failure):
                record = dict(self.record, artifacts={"git": "f" * 64}, processes=[])
                previous = Mock(pid=110)
                child = Mock(pid=111, returncode=None)
                children, handles = [previous], [(previous, 91)]
                before = (self.root / "ownership.json").read_bytes()
                def reap(**kwargs):
                    child.returncode = -runner.signal.SIGTERM
                    return child.returncode
                child.wait.side_effect = (subprocess.TimeoutExpired("fixture-only", 10)
                                          if failure == "wait-timeout" else reap)
                if failure == "terminate-denied":
                    child.terminate.side_effect = PermissionError("fixture-only denial")
                with patch.object(deployment, "require_native_startup"), \
                        patch.object(deployment, "digest", return_value="f" * 64), \
                        patch.object(deployment.subprocess, "Popen", return_value=child), \
                        patch.object(runner.os, "pidfd_open", side_effect=OSError(errno.EMFILE, "fixture-only"),
                                     create=True), \
                        patch.object(deployment.os, "kill") as kill, \
                        patch.object(runner.shutil, "rmtree") as remove, \
                        patch.object(runner.signal, "pidfd_send_signal", create=True) as signal_child:
                    with self.assertRaises((OSError, subprocess.TimeoutExpired)):
                        runner.start_runtime_child(self.root, record, "git", [], {}, children, handles)
                self.assertEqual(children, [previous] if failure == "reaped" else [previous, child])
                self.assertEqual(handles, [(previous, 91)])
                self.assertEqual(record["processes"], [])
                self.assertEqual((self.root / "ownership.json").read_bytes(), before)
                child.terminate.assert_called_once()
                if failure == "terminate-denied":
                    child.wait.assert_not_called()
                else:
                    child.wait.assert_called_once_with(timeout=10)
                kill.assert_not_called()
                signal_child.assert_not_called()
                remove.assert_not_called()

    def test_live_datastore_gets_only_term_and_verified_exit_before_removal(self):
        record = dict(self.record, runner=None, network=None, container="c" * 64, export=None)
        observations = [{"State": {"Running": running}} for running in (True, True, False, False)]
        with patch.object(deployment, "inspect_container", side_effect=observations), \
                patch.object(deployment, "docker") as docker:
            runner.stop(self.root, record, True)
        self.assertEqual([call.args[1:] for call in docker.call_args_list],
                         [("container", "kill", "--signal=TERM", "c" * 64), ("container", "rm", "c" * 64)])

    def test_published_wildcard_listener_requires_explicit_runtime_port(self):
        output = subprocess.CompletedProcess([], 0, b"p111\nn*:22000\n", b"")
        with patch.object(deployment, "process_owned", return_value=True), \
                patch.object(subprocess, "run", return_value=output):
            self.assertFalse(deployment.listener_owned(self.root, {"pid": 111}, 22000))
            self.assertTrue(deployment.listener_owned(self.root, {"pid": 111, "publishedPorts": [22000]}, 22000))
            self.assertFalse(deployment.listener_owned(self.root, {"pid": 111, "publishedPorts": [22001]}, 22000))

    def test_control_rejects_malformed_or_misbound_requests_before_token_or_socket(self):
        for request in ([], 4, {"owner": self.record["owner"], "method": "unknown"},
                        {"owner": "other", "method": "status"},
                        {"owner": self.record["owner"], "method": "status"}):
            with self.subTest(request=request), patch.dict(os.environ), \
                    patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(json.dumps(request).encode()))), \
                    patch.object(runner, "read_private") as read, patch.object(runner.socket, "socket") as socket:
                with self.assertRaises(deployment.Refused):
                    runner.runtime_control(self.root)
                read.assert_not_called()
                socket.assert_not_called()

    def test_control_timeout_does_not_retry_or_expose_authentication_material(self):
        owner = self.record["owner"]
        root = self.root / ("runtime-" + owner)
        deployment.private_write(self.root / "control-token", "private-fixture-token")
        connection = Mock()
        connection.connect.side_effect = TimeoutError()
        output = io.StringIO()
        with patch.dict(os.environ), \
                patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(
                    json.dumps({"owner": owner, "method": "status"}).encode()))), \
                patch.object(runner.socket, "socket") as socket, contextlib.redirect_stdout(output):
            socket.return_value.__enter__.return_value = connection
            runner.runtime_control(root)
        connection.connect.assert_called_once()
        self.assertEqual(json.loads(output.getvalue()), {"owner": owner, "state": "busy"})
        self.assertNotIn("private-fixture-token", output.getvalue())

    def test_delayed_startup_control_socket_reports_busy_without_deletion(self):
        owner = self.record["owner"]
        root = self.root / ("runtime-" + owner)
        deployment.private_write(self.root / "control-token", "private-fixture-token")
        for failure in (FileNotFoundError(), ConnectionRefusedError()):
            with self.subTest(failure=type(failure).__name__):
                connection = Mock()
                connection.connect.side_effect = failure
                output = io.StringIO()
                with patch.dict(os.environ), \
                        patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(
                            json.dumps({"owner": owner, "method": "shutdown"}).encode()))), \
                        patch.object(runner.socket, "socket") as socket, \
                        patch.object(runner.os, "unlink") as unlink, contextlib.redirect_stdout(output):
                    socket.return_value.__enter__.return_value = connection
                    runner.runtime_control(root)
                self.assertEqual(json.loads(output.getvalue()), {"owner": owner, "state": "busy"})
                connection.connect.assert_called_once()
                unlink.assert_not_called()
                self.assertNotIn("private-fixture-token", output.getvalue())

    def test_pid1_survives_startup_receipt_failure_and_refused_child_shutdown(self):
        self.assert_runtime_startup_failure("git-start", RuntimeError("secret child output"), "unexpected")

    def test_startup_failures_report_fixed_stages_and_sanitized_categories(self):
        for stage, error, kind in (
                ("source-verification", PermissionError("secret source"), "permission"),
                ("git-start", deployment.Refused("secret refusal"), "refused"),
                ("git-start", subprocess.TimeoutExpired("secret command", 1, output=b"secret"), "timeout"),
                ("git-start", OSError("secret path"), "os-error")):
            with self.subTest(stage=stage, kind=kind):
                self.assert_runtime_startup_failure(stage, error, kind)

    def assert_runtime_startup_failure(self, failure_stage, failure, failure_kind):
        class ObservedSurvival(BaseException):
            pass
        owner = self.record["owner"]
        image = self.root / ("linux-image-" + uuid.uuid4().hex)
        artifacts = self.root / ("linux-artifacts-" + uuid.uuid4().hex)
        parent = image / ".gitstore"
        parent.mkdir(parents=True)
        (image / "config").mkdir()
        shutil.copyfile(deployment.REPO / "config/config.toml", image / "config/config.toml")
        artifacts.mkdir()
        root = parent / ("runtime-" + owner)
        manifest = {"sourceSHA256": "f" * 64}
        (image / ".isolated-source.json").write_text(json.dumps(manifest))
        header = bytearray(64)
        header[:6] = b"\x7fELF\x02\x01"
        header[18:20] = (183).to_bytes(2, "little")
        proof = {"sourceSHA256": manifest["sourceSHA256"], "artifacts": {}}
        for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT):
            program = artifacts / role
            program.write_bytes(header + role.encode())
            proof["artifacts"][role] = {"sha256": deployment.digest(program),
                                       "bytes": program.stat().st_size, "architecture": "arm64"}
        (artifacts / "attestation.json").write_text(json.dumps(proof))
        deployment.private_write(parent / "input.json", json.dumps({
            "owner": owner, "ports": list(range(20000, 20010)),
            "scylla": "gitstore-isolated-" + owner + ":9042", "attestation": proof}))
        deployment.private_write(parent / "control-token", "fresh-fixture-control")
        server = Mock()
        child = Mock(pid=111)
        original_save = deployment.save
        observed = {"state": "starting", "responses": 0}
        def save(directory, record):
            observed["state"] = record["state"]
            if record["state"] == "failed":
                observed["startupException"] = sys.exception()
                observed["failure"] = (record["failureStage"], record["failureKind"])
                raise OSError("synthetic receipt failure")
            original_save(directory, record)
            if record["state"] == "cleanup-refused":
                raise RuntimeError("secret cleanup receipt failure")
        def command(args, **kwargs):
            path = root / "users.yaml"
            if not path.exists():
                deployment.private_write(path, "fresh fixture users")
            return b""
        def spawn(directory, record, role, args, env, **kwargs):
            if role == "git":
                raise failure
            kwargs["on_spawn"](child)
            record["processes"].append({"pid": 111, "executable": role})
            return child
        def select(read, *args):
            if (failure_stage == "source-verification" and observed["responses"] == 2
                    or observed["state"] == "cleanup-refused" and observed["responses"] == 4):
                raise ObservedSurvival()
            return ([server], [], []) if observed["state"] in ("failed", "cleanup-refused") else ([], [], [])
        def accept():
            method = "shutdown" if observed["responses"] == 2 else "status"
            observed["responses"] += 1
            connection = Mock()
            connection.__enter__ = Mock(return_value=connection)
            connection.__exit__ = Mock(return_value=False)
            stream = Mock()
            stream.__enter__ = Mock(return_value=stream)
            stream.__exit__ = Mock(return_value=False)
            stream.readline.return_value = json.dumps(
                {"owner": owner, "method": method, "token": "wrong" if observed["responses"] == 1
                 else "fresh-fixture-control"}).encode()
            connection.makefile.return_value = stream
            def check_response(payload):
                response = json.loads(payload)
                if observed["responses"] == 1:
                    self.assertEqual(response, {"error": "unauthorized"})
                elif method == "status":
                    state = "failed" if observed["responses"] == 2 else "cleanup-refused"
                    self.assertEqual(response, {"owner": owner, "state": state, "qualification": False,
                                                "failureStage": failure_stage, "failureKind": failure_kind})
                self.assertNotIn("secret", payload.decode())
            connection.sendall.side_effect = check_response
            return connection, None
        server.accept.side_effect = accept
        with patch.dict(os.environ), patch.object(runner, "IMAGE_ROOT", image), \
                patch.object(runner, "IMAGE_ARTIFACTS", artifacts), patch.object(deployment, "REPO", image), \
                patch.object(deployment, "require_native_startup"), \
                patch.object(runner, "verify_source", side_effect=failure if failure_stage == "source-verification" else None), \
                patch.object(runner.socket, "socket", return_value=server), patch.object(runner.signal, "signal"), \
                patch.object(runner.select, "select", side_effect=select), \
                patch.object(deployment, "save", side_effect=save), patch.object(deployment, "command", side_effect=command), \
                patch.object(deployment, "start_process", side_effect=spawn), patch.object(deployment, "await_endpoint"), \
                patch.object(runner.os, "pidfd_open", return_value=301, create=True), \
                patch.object(runner.signal, "pidfd_send_signal", side_effect=PermissionError("fixture denial"), create=True), \
                patch.object(runner.os, "kill") as kill:
            with self.assertRaises(ObservedSurvival, msg=observed):
                runner.runtime(root)
            if failure_stage != "source-verification":
                self.assertEqual(deployment.load(root)["state"], "cleanup-refused")
        child.wait.assert_not_called()
        server.close.assert_not_called()
        kill.assert_not_called()
        self.assertIs(observed["startupException"], failure)
        self.assertEqual(observed["failure"], (failure_stage, failure_kind))
        self.assertEqual(observed["responses"], 2 if failure_stage == "source-verification" else 4)


class CapabilitiesControlTests(unittest.TestCase):
    setUp = DeploymentTests.setUp
    tearDown = DeploymentTests.tearDown

    def fixture(self):
        record = dict(self.record, ports=list(range(20000, 20010)), state="started-unqualified",
                      artifacts={runner.CAPABILITIES_TEST_ARTIFACT: "digest"},
                      attestation={"artifacts": {runner.CAPABILITIES_TEST_ARTIFACT: {}}})
        name = "runtime-" + record["owner"]
        runtime = self.root / "runtime" / name
        runtime.mkdir(parents=True, mode=0o700)
        container = runner.IMAGE_ROOT / ".gitstore" / name
        for token in ("admin-token", "actor-token"):
            deployment.private_write(runtime / token, "private-fixture-token")
        values = {
            "RBAC_TEST_API_A": "http://127.0.0.1:20002",
            "RBAC_TEST_API_B": "http://127.0.0.1:20006",
            "RBAC_TEST_GIT_URL": "http://127.0.0.1:20003",
            "RBAC_TEST_NAMESPACE": record["namespace"],
            "RBAC_TEST_TOKEN_FILE": str(container / "admin-token"),
            "CAPABILITIES_DISCOVERY_TEST_METADATA_CONTROL_ORIGIN": "http://127.0.0.1:20001",
        }
        deployment.private_write(runtime / "test-environment.json", json.dumps(values))
        return record, runtime, container, values

    def test_container_token_path_maps_to_real_private_host_file(self):
        record, runtime, container, values = self.fixture()
        self.assertEqual(runner.validate_capabilities_test_environment(
            runtime, record, container_root=container), values)
        values["RBAC_TEST_TOKEN_FILE"] = str(runtime / "admin-token")
        (runtime / "test-environment.json").write_text(json.dumps(values))
        with self.assertRaises(deployment.Refused):
            runner.validate_capabilities_test_environment(runtime, record, container_root=container)

    def test_missing_prerequisites_and_gates_refuse_before_control(self):
        record, runtime, container, values = self.fixture()
        gates = {key: "1" for key in ("CAPABILITIES_DISCOVERY_TEST_RUN",
                 "CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT", "RBAC_TEST_RUN",
                 "RBAC_TEST_OWNED_DEPLOYMENT")}
        with patch.dict(os.environ, {}, clear=True), patch.object(runner, "control") as control:
            for missing in gates:
                with self.subTest(gate=missing), patch.dict(os.environ, {
                        key: value for key, value in gates.items() if key != missing}, clear=True):
                    with self.assertRaises(deployment.Refused):
                        runner.run_capabilities_discovery(self.root, record)
            control.assert_not_called()
        for key in values:
            with self.subTest(missing=key):
                (runtime / "test-environment.json").write_text(json.dumps(
                    {k: v for k, v in values.items() if k != key}))
                with self.assertRaises(deployment.Refused):
                    runner.validate_capabilities_test_environment(runtime, record, container_root=container)
        (runtime / "test-environment.json").write_text(json.dumps(values))
        (runtime / "admin-token").chmod(0o644)
        with self.assertRaises(deployment.Refused):
            runner.validate_capabilities_test_environment(runtime, record, container_root=container)
        (runtime / "admin-token").chmod(0o600)
        (runtime / "admin-token").write_text("")
        with self.assertRaises(deployment.Refused):
            runner.validate_capabilities_test_environment(runtime, record, container_root=container)
        (runtime / "admin-token").unlink()
        with self.assertRaises(OSError):
            runner.validate_capabilities_test_environment(runtime, record, container_root=container)

    def test_unknown_control_selector_never_contacts_runtime(self):
        with patch.object(runner, "inspect_runner") as inspect, patch.object(deployment, "docker") as docker:
            with self.assertRaises(deployment.Refused):
                runner.control(self.root, self.record, "arbitrary-test")
        inspect.assert_not_called()
        docker.assert_not_called()

    def test_control_token_requires_private_file_and_uses_unix_socket_only(self):
        root = self.root / ("runtime-" + self.record["owner"])
        root.mkdir(mode=0o700)
        token = self.root / "control-token"
        deployment.private_write(token, "private-fixture-token")
        request = {"owner": self.record["owner"], "method": "status"}
        connection = Mock()
        connection.makefile.return_value.readline.return_value = json.dumps(
            {"owner": self.record["owner"], "state": "starting"}).encode() + b"\n"
        output = io.StringIO()
        with patch.dict(os.environ), \
                patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(json.dumps(request).encode()))), \
                patch.object(runner.socket, "socket") as make_socket, contextlib.redirect_stdout(output):
            make_socket.return_value.__enter__.return_value = connection
            runner.runtime_control(root)
        make_socket.assert_called_once_with(socket.AF_UNIX)
        connection.connect.assert_called_once_with(str(root / "control.sock"))
        message = json.loads(connection.sendall.call_args.args[0])
        self.assertEqual(message, dict(request, token="private-fixture-token"))
        self.assertNotIn("private-fixture-token", output.getvalue())
        token.chmod(0o644)
        with patch.dict(os.environ), \
                patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(json.dumps(request).encode()))), \
                patch.object(runner.socket, "socket") as make_socket:
            with self.assertRaises(deployment.Refused):
                runner.runtime_control(root)
            make_socket.assert_not_called()

    def test_host_control_uses_verified_mount_and_never_transports_probe_token(self):
        record, item = RunnerTests.runtime_receipt(self)
        fixture_record, runtime, container, values = self.fixture()
        record.update(namespace=fixture_record["namespace"])
        deployment.private_write(self.root / "runtime" / "control-token", "separate-control-token")
        probe_token = (runtime / "admin-token").read_text()
        runner.validate_capabilities_test_environment(runtime, record, container_root=container)
        connection = Mock()
        connection.makefile.return_value.readline.return_value = json.dumps({
            "owner": record["owner"], "state": "running", "untrusted": probe_token,
        }).encode() + b"\n"
        output = io.StringIO()

        def docker(_root, *args, **kwargs):
            if args[:2] == ("container", "inspect"):
                return json.dumps([item]).encode()
            self.assertEqual(args[:2], ("exec", "--interactive"))
            self.assertEqual(json.loads(kwargs["data"]),
                             {"method": "capabilities-discovery", "owner": record["owner"]})
            self.assertNotIn(probe_token, repr((args, kwargs)))
            with patch.dict(os.environ), \
                    patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(kwargs["data"]))), \
                    patch.object(runner.socket, "socket") as make_socket, \
                    contextlib.redirect_stdout(output):
                make_socket.return_value.__enter__.return_value = connection
                runner.runtime_control(runtime)
            return output.getvalue().encode()

        with patch.object(deployment, "docker", side_effect=docker):
            response = runner.control(self.root, record, "capabilities-discovery")
        self.assertEqual(response, {"owner": record["owner"], "state": "running"})
        self.assertEqual(json.loads(connection.sendall.call_args.args[0]), {
            "method": "capabilities-discovery", "owner": record["owner"], "token": "separate-control-token",
        })
        self.assertNotIn(probe_token, output.getvalue())
        self.assertEqual(item["Mounts"][0]["Source"], str(runtime.parent))
        self.assertEqual(item["Mounts"][0]["Destination"], str(container.parent))
        self.assertEqual(values["RBAC_TEST_TOKEN_FILE"], str(container / "admin-token"))

    def test_runtime_creation_uses_host_owned_private_mount_not_token_arguments(self):
        with RunnerTests.host_start(self) as (record, calls, _, _):
            runner.start(self.root, record, "cached-scylla")
        runtime = self.root / "runtime" / ("runtime-" + record["owner"])
        token = (runtime / "admin-token").read_text()
        create = next(call for call in calls if call[:2] == ("container", "create")
                      and call[call.index("--name") + 1].endswith("-runtime"))
        self.assertEqual(create.count("--mount"), 1)
        self.assertEqual(create[create.index("--mount") + 1],
                         f"type=bind,source={runtime.parent},target={runner.IMAGE_ROOT / '.gitstore'}")
        self.assertEqual(create[create.index("--user") + 1], f"{os.getuid()}:{os.getgid()}")
        self.assertEqual(stat.S_IMODE(runtime.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE((runtime / "admin-token").stat().st_mode), 0o600)
        self.assertNotIn(token, repr(calls))

    def test_control_rejects_sensitive_status_fields_without_echo(self):
        root = self.root / ("runtime-" + self.record["owner"])
        root.mkdir(mode=0o700)
        deployment.private_write(self.root / "control-token", "control-token")
        request = {"owner": self.record["owner"], "method": "status"}
        marker = "private-fixture-token"
        for field in ("state", "failureStage", "failureKind", "capabilitiesDiscoveryTest", "name"):
            connection = Mock()
            response = {"owner": request["owner"], "state": "failed", field: marker}
            connection.makefile.return_value.readline.return_value = json.dumps(response).encode() + b"\n"
            output = io.StringIO()
            with self.subTest(field=field), patch.dict(os.environ), \
                    patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(json.dumps(request).encode()))), \
                    patch.object(runner.socket, "socket") as make_socket, \
                    contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
                make_socket.return_value.__enter__.return_value = connection
                with self.assertRaises(deployment.Refused) as error:
                    runner.runtime_control(root)
            self.assertNotIn(marker, str(error.exception))
            self.assertNotIn(marker, output.getvalue())

    def test_control_preserves_valid_status_but_omits_arbitrary_fields(self):
        root = self.root / ("runtime-" + self.record["owner"])
        root.mkdir(mode=0o700)
        deployment.private_write(self.root / "control-token", "control-token")
        request = {"owner": self.record["owner"], "method": "status"}
        response = dict(request, state="started-unqualified", name=self.record["name"], qualification=False,
                        processes=[{"pid": 42, "executable": "git", "state": "live"}],
                        liveProcesses=1, gitReady=True, capabilitiesDiscoveryTest="passed",
                        extra="private-fixture-token")
        response.pop("method")
        connection = Mock()
        connection.makefile.return_value.readline.return_value = json.dumps(response).encode() + b"\n"
        output = io.StringIO()
        with patch.dict(os.environ), \
                patch.object(runner.sys, "stdin", Mock(buffer=io.BytesIO(json.dumps(request).encode()))), \
                patch.object(runner.socket, "socket") as make_socket, contextlib.redirect_stdout(output):
            make_socket.return_value.__enter__.return_value = connection
            runner.runtime_control(root)
        response.pop("extra")
        self.assertEqual(json.loads(output.getvalue()), response)

    def test_invalid_control_and_status_data_cannot_echo_child_output(self):
        record = dict(self.record, runner="a" * 64)
        marker = "private-fixture-token"
        for value in (marker.encode(), json.dumps([marker]).encode(),
                      json.dumps({"owner": record["owner"], "state": marker}).encode(),
                      json.dumps({"owner": record["owner"], "state": "failed",
                                  "failureStage": marker}).encode(),
                      json.dumps({"owner": record["owner"], "state": "failed",
                                  "processes": [{"pid": 42, "state": "live",
                                                 "executable": marker}]}).encode()):
            output = io.StringIO()
            with self.subTest(value=value), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                    patch.object(deployment, "docker", return_value=value), \
                    contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
                with self.assertRaises(deployment.Refused) as error:
                    runner.status(self.root, record)
            self.assertNotIn(marker, str(error.exception))
            self.assertNotIn(marker, output.getvalue())

    def test_internal_invocation_uses_private_file_and_suppresses_output(self):
        record, runtime, _, values = self.fixture()
        values["RBAC_TEST_TOKEN_FILE"] = str(runtime / "admin-token")
        (runtime / "test-environment.json").write_text(json.dumps(values))
        child = Mock(pid=42, stdout=Mock())
        children, handles = [], []
        with patch.object(deployment, "digest", return_value="digest"), \
                patch.object(runner.subprocess, "Popen", return_value=child) as popen, \
                patch.object(runner.os, "pidfd_open", return_value=17, create=True), \
                patch.object(runner.os, "set_blocking"):
            self.assertIs(runner.start_capabilities_test_child(runtime, record, children, handles), child)
        args, kwargs = popen.call_args
        self.assertIn("-test.run=^" + runner.CAPABILITIES_TEST_NAME + "$", args[0])
        self.assertIn("-test.v", args[0])
        self.assertEqual(kwargs["env"]["RBAC_TEST_TOKEN_FILE"], str(runtime / "admin-token"))
        self.assertNotIn("private-fixture-token", repr((args, kwargs)))
        self.assertEqual(kwargs["stdout"], subprocess.PIPE)
        self.assertEqual(kwargs["stderr"], subprocess.DEVNULL)
        self.assertEqual(handles, [(child, 17)])

    def test_result_rejects_skips_unselected_failed_and_overflow(self):
        name = runner.CAPABILITIES_TEST_NAME.encode()
        passed = b"=== RUN   " + name + b"\n--- PASS: " + name + b" (0.01s)\nPASS\n"
        self.assertTrue(runner.capabilities_test_passed(0, passed, False))
        for code, output, overflow in (
                (0, b"PASS\n", False), (1, passed, False), (0, passed, True),
                (0, passed.replace(b"--- PASS:", b"--- SKIP:"), False),
                (0, passed + b"    --- SKIP: nested (0.00s)\n", False)):
            self.assertFalse(runner.capabilities_test_passed(code, output, overflow))

    def test_real_child_is_bounded_and_never_emits_its_output(self):
        record, runtime, _, values = self.fixture()
        values["RBAC_TEST_TOKEN_FILE"] = str(runtime / "admin-token")
        (runtime / "test-environment.json").write_text(json.dumps(values))
        program = runtime / runner.CAPABILITIES_TEST_ARTIFACT
        program.write_text(
            "#!" + sys.executable + "\n"
            "import os, sys\n"
            "assert sys.argv[1] == " + repr("-test.run=^" + runner.CAPABILITIES_TEST_NAME + "$") + "\n"
            "assert all(os.environ.get(k) == '1' for k in "
            "('CAPABILITIES_DISCOVERY_TEST_RUN', 'CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT', "
            "'RBAC_TEST_RUN', 'RBAC_TEST_OWNED_DEPLOYMENT'))\n"
            "assert open(os.environ['RBAC_TEST_TOKEN_FILE']).read() == 'private-fixture-token'\n"
            "print(open(os.environ['RBAC_TEST_TOKEN_FILE']).read())\n"
            "print('private-fixture-token', file=sys.stderr)\n"
            "print('=== RUN   ' + " + repr(runner.CAPABILITIES_TEST_NAME) + ")\n"
            "print('--- PASS: ' + " + repr(runner.CAPABILITIES_TEST_NAME) + " + ' (0.01s)')\n"
            "print('PASS')\n")
        program.chmod(0o700)
        record["artifacts"][runner.CAPABILITIES_TEST_ARTIFACT] = deployment.digest(program)
        output = io.StringIO()
        with patch.object(runner.os, "pidfd_open", return_value=17, create=True), \
                contextlib.redirect_stdout(output):
            child = runner.start_capabilities_test_child(runtime, record, [], [])
            child.wait(timeout=10)
            collected = bytearray()
            overflow, eof = runner.collect_capabilities_output(child, collected, False, False)
        self.assertTrue(eof)
        self.assertTrue(runner.capabilities_test_passed(child.returncode, collected, overflow))
        self.assertEqual(output.getvalue(), "")
        collected = bytearray()
        with patch.object(runner.os, "read", side_effect=[b"x" * 65536, b"private-fixture-token", b""]):
            fake = Mock()
            overflow, eof = runner.collect_capabilities_output(fake, collected, False, False)
        self.assertTrue(overflow and eof)
        self.assertEqual(len(collected), 65536)
        self.assertFalse(runner.capabilities_test_passed(0, collected, overflow))

    def test_real_child_failure_and_skip_output_remains_private(self):
        record, runtime, _, values = self.fixture()
        values["RBAC_TEST_TOKEN_FILE"] = str(runtime / "admin-token")
        (runtime / "test-environment.json").write_text(json.dumps(values))
        program = runtime / runner.CAPABILITIES_TEST_ARTIFACT
        for text, code in (("--- FAIL: " + runner.CAPABILITIES_TEST_NAME + " (0.01s)", 1),
                           ("--- SKIP: " + runner.CAPABILITIES_TEST_NAME + " (0.01s)", 0)):
            program.write_text("#!" + sys.executable + "\nimport os, sys\n"
                               "print(open(os.environ['RBAC_TEST_TOKEN_FILE']).read())\n"
                               "print('private-fixture-token', file=sys.stderr)\n"
                               "print(" + repr(text) + ")\nsys.exit(" + str(code) + ")\n")
            program.chmod(0o700)
            record["artifacts"][runner.CAPABILITIES_TEST_ARTIFACT] = deployment.digest(program)
            output = io.StringIO()
            with self.subTest(code=code), patch.object(runner.os, "pidfd_open", return_value=17, create=True), \
                    contextlib.redirect_stdout(output), contextlib.redirect_stderr(output):
                child = runner.start_capabilities_test_child(runtime, record, [], [])
                child.wait(timeout=10)
                collected = bytearray()
                overflow, eof = runner.collect_capabilities_output(child, collected, False, False)
            self.assertTrue(eof)
            self.assertFalse(runner.capabilities_test_passed(child.returncode, collected, overflow))
            self.assertEqual(output.getvalue(), "")

    def test_host_reports_only_fixed_status(self):
        record, _, _, _ = self.fixture()
        record["artifacts"] = {}
        record["network"] = "e" * 64
        gates = {key: "1" for key in ("CAPABILITIES_DISCOVERY_TEST_RUN",
                 "CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT", "RBAC_TEST_RUN",
                 "RBAC_TEST_OWNED_DEPLOYMENT")}
        for state in ("passed", "failed", "unexpected"):
            response = [{"state": "running"}, {"capabilitiesDiscoveryTest": state,
                                                 "untrusted": "private-fixture-token"}]
            output = io.StringIO()
            with self.subTest(state=state), patch.dict(os.environ, gates, clear=True), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": True}}), \
                    patch.object(deployment, "docker", return_value=b"[]"), \
                    patch.object(deployment, "network_owned", return_value=True), \
                    patch.object(runner, "control", side_effect=response), \
                    contextlib.redirect_stdout(output):
                if state == "passed":
                    runner.run_capabilities_discovery(self.root, record)
                else:
                    with self.assertRaises(deployment.Refused) as error:
                        runner.run_capabilities_discovery(self.root, record)
                    self.assertNotIn("private-fixture-token", str(error.exception))
            self.assertEqual(output.getvalue(), "")


class GoCacheTests(unittest.TestCase):
    setUp = DeploymentTests.setUp
    tearDown = DeploymentTests.tearDown

    def cache_file(self, prefix, suffix):
        return Path(str(prefix) + suffix)

    @contextlib.contextmanager
    def fixture(self):
        source = self.root / ("go-source-" + uuid.uuid4().hex)
        cache = self.root / ("user-cache-" + uuid.uuid4().hex)
        source.mkdir()
        cache.mkdir()
        module = "github.com/google/uuid"
        def cached(version):
            mod = ("module " + module + "\ngo 1.27.2\n").encode()
            archive = io.BytesIO()
            with zipfile.ZipFile(archive, "w") as bundle:
                bundle.writestr(module + "@" + version + "/go.mod", mod)
                bundle.writestr(module + "@" + version + "/lib.go", b"package lib\nconst Value = 1\n")
            prefix = cache / module / "@v" / version
            prefix.parent.mkdir(parents=True, exist_ok=True)
            zip_data = archive.getvalue()
            self.cache_file(prefix, ".zip").write_bytes(zip_data)
            self.cache_file(prefix, ".mod").write_bytes(mod)
            self.cache_file(prefix, ".info").write_text("operator-credential-marker")
            return prefix, mod, zip_data
        version = "v1.2.3"
        prefix, mod, zip_data = cached(version)
        integration_version = "v1.3.0"
        _, integration_mod, integration_zip = cached(integration_version)
        (cache / "unrelated-private-file").write_text("operator-credential-marker")
        paths = sorted(["gitstore-api/go.mod", "gitstore-api/go.sum", "gitstore-api/main.go",
                        "shared/lifecycle/go.mod", "tests/integration/go.mod", "tests/integration/go.sum",
                        "tests/integration/capabilities_discovery_test.go",
                        "tests/integration/internal/await/await.go",
                        "shared/secretmaterial/go.mod", "rust-toolchain.toml", *runner.TOOLS])
        for name in paths:
            target = source / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("fixture source")
        (source / "gitstore-api/go.mod").write_text(
            "module github.com/gitstore-dev/gitstore/api\ngo 1.27.2\nrequire (\n"
            " github.com/gocql/gocql v1.0.0\n github.com/gitstore-dev/gitstore/lifecycle v0.0.0\n)\n"
            "replace github.com/gocql/gocql => github.com/google/uuid v1.2.3\n"
            "replace github.com/gitstore-dev/gitstore/lifecycle => ../shared/lifecycle\n")
        (source / "shared/lifecycle/go.mod").write_text(
            "module github.com/gitstore-dev/gitstore/lifecycle\ngo 1.27.2\n"
            "require github.com/google/uuid v1.2.3\n")
        (source / "tests/integration/go.mod").write_text(
            "module github.com/gitstore-dev/gitstore/tests/integration\ngo 1.27.2\n"
            "require (\n github.com/google/uuid v1.3.0\n"
            " github.com/gitstore-dev/gitstore/secretmaterial v0.0.0\n)\n"
            "replace github.com/gitstore-dev/gitstore/secretmaterial => ../../shared/secretmaterial\n")
        (source / "tests/integration/go.sum").write_text(
            module + " " + integration_version + " "
            + runner.go_zip_h1(integration_zip, module, integration_version) + "\n"
            + module + " " + integration_version + "/go.mod "
            + runner.go_h1([("go.mod", integration_mod)]) + "\n")
        (source / "shared/secretmaterial/go.mod").write_text(
            "module github.com/gitstore-dev/gitstore/secretmaterial\ngo 1.27.2\n")
        (source / "gitstore-api/main.go").write_text(
            'package main\nimport lib "github.com/gocql/gocql"\nfunc main() { _ = lib.Value }\n')
        (source / "gitstore-api/go.sum").write_text(
            module + " " + version + " " + runner.go_zip_h1(zip_data, module, version) + "\n"
            + module + " " + version + "/go.mod " + runner.go_h1([("go.mod", mod)]) + "\n")
        (source / "rust-toolchain.toml").write_text('[toolchain]\nchannel="1.99.1"\n')
        with patch.object(deployment, "REPO", source), patch.object(runner, "source_paths", return_value=paths), \
                patch.object(deployment, "command", return_value=b"1" * 40):
            yield source, cache, source / ".gitstore" / "fresh", prefix

    def test_owned_cache_is_reproducible_selected_and_attested_without_changing_user_cache(self):
        with self.fixture() as (source, cache, root, _):
            before = {str(p.relative_to(cache)): (p.read_bytes(), p.stat().st_ino)
                      for p in cache.rglob("*") if p.is_file()}
            with patch.object(deployment, "docker") as docker:
                record = runner.prepare(root, go_cache=cache)
                second = runner.prepare(root.with_name("second"), go_cache=cache)
                snapshot, manifest = runner.snapshot(root, record)
                data = runner.build_archive(snapshot, manifest)
            docker.assert_not_called()
            self.assertEqual(record["sourceSHA256"], second["sourceSHA256"])
            self.assertEqual(record["goDependenciesSHA256"], second["goDependenciesSHA256"])
            self.assertEqual(before, {str(p.relative_to(cache)): (p.read_bytes(), p.stat().st_ino)
                                      for p in cache.rglob("*") if p.is_file()})
            self.assertNotIn(b"operator-credential-marker", data)
            metadata = json.loads((snapshot / runner.GO_CACHE / "manifest.json").read_bytes())
            self.assertEqual([(item["module"], item["version"]) for item in metadata["modules"]],
                             [("github.com/google/uuid", "v1.2.3"),
                              ("github.com/google/uuid", "v1.3.0")])
            self.assertEqual(len(metadata["files"]), 8)
            self.assertEqual(manifest["goDependenciesSHA256"], record["goDependenciesSHA256"])

    def test_missing_or_mismatched_cache_fails_explicitly_without_download_or_docker(self):
        for failure in ("missing", "zip", "mod", "integration-missing", "integration-checksum"):
            with self.subTest(failure=failure), self.fixture() as (source, cache, root, prefix):
                integration_prefix = cache / "github.com/google/uuid/@v/v1.3.0"
                if failure == "missing":
                    self.cache_file(prefix, ".zip").unlink()
                elif failure == "zip":
                    with zipfile.ZipFile(self.cache_file(prefix, ".zip"), "w") as bundle:
                        bundle.writestr("github.com/google/uuid@v1.2.3/lib.go", "changed")
                elif failure == "mod":
                    self.cache_file(prefix, ".mod").write_text("changed")
                elif failure == "integration-missing":
                    self.cache_file(integration_prefix, ".zip").unlink()
                else:
                    (source / "tests/integration/go.sum").write_text("")
                with patch.object(deployment, "docker") as docker:
                    expected = "github.com/google/uuid@v1.3.0" if failure.startswith("integration-") \
                        else "github.com/google/uuid@v1.2.3"
                    with self.assertRaisesRegex(deployment.GoDependencyError, expected):
                        runner.prepare(root, go_cache=cache)
                docker.assert_not_called()
                self.assertEqual(deployment.load(root)["state"], "prepared")

    def test_symlink_ancestor_leaf_and_special_cache_files_are_refused(self):
        for failure in ("ancestor", "leaf", "fifo"):
            with self.subTest(failure=failure), self.fixture() as (_, cache, root, prefix):
                if failure == "ancestor":
                    linked = cache.with_name(cache.name + "-link")
                    linked.symlink_to(cache)
                    cache = linked
                else:
                    self.cache_file(prefix, ".zip").unlink()
                    if failure == "leaf":
                        self.cache_file(prefix, ".zip").symlink_to("/outside-denied-resource")
                    else:
                        os.mkfifo(self.cache_file(prefix, ".zip"))
                with patch.object(deployment, "docker") as docker:
                    with self.assertRaises((OSError, deployment.Refused)):
                        runner.prepare(root, go_cache=cache)
                docker.assert_not_called()

    def test_private_or_unpinned_required_module_is_never_read_from_cache(self):
        for change in ("private", "unpinned"):
            with self.subTest(change=change), self.fixture() as (source, cache, root, _):
                if change == "private":
                    (source / "shared/lifecycle/go.mod").write_text(
                        "module github.com/gitstore-dev/gitstore/lifecycle\n"
                        "require private.internal/company v1.0.0\n")
                else:
                    (source / "gitstore-api/go.sum").write_text("")
                original = runner.entry
                def entry(directory, relative):
                    self.assertNotEqual(directory, cache)
                    return original(directory, relative)
                with patch.object(runner, "entry", side_effect=entry), \
                        self.assertRaises(deployment.GoDependencyError):
                    runner.prepare(root, go_cache=cache)

    def test_unknown_github_modules_and_aliases_are_rejected_before_copy_or_visibility_checks(self):
        cases = [
            ("github.com/acme/private", None),
            ("github.com/google/uuid/private", None),
            ("github.com/google/uuid", "github.com/acme/private"),
            ("github.com/acme/private", "github.com/google/uuid"),
        ]
        for requested, replacement in cases:
            with self.subTest(requested=requested, replacement=replacement), \
                    self.fixture() as (source, cache, root, _):
                module = replacement or requested
                mod = ("module " + module + "\ngo 1.27.2\n").encode()
                archive = io.BytesIO()
                with zipfile.ZipFile(archive, "w") as bundle:
                    bundle.writestr(module + "@v1.2.3/go.mod", mod)
                (source / "gitstore-api/go.mod").write_text(
                    "module github.com/gitstore-dev/gitstore/api\nrequire " + requested + " v1.2.3\n"
                    + ("replace " + requested + " => " + replacement + " v1.2.3\n" if replacement else ""))
                (source / "gitstore-api/go.sum").write_text(
                    module + " v1.2.3 " + runner.go_zip_h1(archive.getvalue(), module, "v1.2.3") + "\n"
                    + module + " v1.2.3/go.mod " + runner.go_h1([("go.mod", mod)]) + "\n")
                original = runner.entry
                def entry(directory, relative):
                    self.assertNotEqual(directory, cache)
                    return original(directory, relative)
                with patch.object(runner, "entry", side_effect=entry), \
                        patch.object(deployment, "docker") as docker, \
                        patch.object(deployment.urllib.request, "urlopen") as network, \
                        self.assertRaises(deployment.GoDependencyError):
                    runner.prepare(root, go_cache=cache)
                docker.assert_not_called()
                network.assert_not_called()
                self.assertFalse((root / "image-context/source" / runner.GO_CACHE).exists())

    def test_directory_entry_archives_are_refused_for_both_correct_and_file_only_checksums(self):
        for checksum in ("directory-included", "file-only"):
            with self.subTest(checksum=checksum), self.fixture() as (source, cache, root, prefix):
                module, version = "github.com/google/uuid", "v1.2.3"
                mod = self.cache_file(prefix, ".mod").read_bytes()
                members = [(module + "@" + version + "/", b""),
                           (module + "@" + version + "/go.mod", mod)]
                archive = io.BytesIO()
                with zipfile.ZipFile(archive, "w") as bundle:
                    for name, data in members:
                        bundle.writestr(name, data)
                self.cache_file(prefix, ".zip").write_bytes(archive.getvalue())
                expected = runner.go_h1(members if checksum == "directory-included" else members[1:])
                (source / "gitstore-api/go.sum").write_text(
                    module + " " + version + " " + expected + "\n"
                    + module + " " + version + "/go.mod " + runner.go_h1([("go.mod", mod)]) + "\n")
                with patch.object(deployment, "docker") as docker, \
                        self.assertRaisesRegex(deployment.GoDependencyError, "ZIP directory entries are unsupported"):
                    runner.prepare(root, go_cache=cache)
                docker.assert_not_called()
                owned = root / "image-context/source" / runner.GO_CACHE
                self.assertFalse(list(owned.rglob("*.zip")))

    def test_added_removed_or_modified_owned_cache_prevents_build_before_docker(self):
        for change in ("added", "removed", "modified"):
            with self.subTest(change=change), self.fixture() as (_, cache, root, _):
                record = runner.prepare(root, go_cache=cache)
                snapshot = root / "image-context/source"
                owned = snapshot / runner.GO_CACHE
                if change == "added":
                    (owned / "unexpected-private-file").write_text("private")
                else:
                    target = next((owned / "download").rglob("*.mod"))
                    target.unlink() if change == "removed" else target.write_text("changed")
                with patch.object(deployment, "docker") as docker:
                    with self.assertRaises((deployment.Refused, OSError)):
                        runner.build(root, record, "api", "rust", "python")
                docker.assert_not_called()

    def test_module_zip_rejects_duplicate_traversal_and_symlink_members(self):
        for failure in ("duplicate", "traversal", "symlink"):
            with self.subTest(failure=failure):
                archive = io.BytesIO()
                with zipfile.ZipFile(archive, "w") as bundle:
                    name = "github.com/google/uuid@v1.2.3/lib.go"
                    if failure == "traversal":
                        name = "github.com/google/uuid@v1.2.3/../private"
                    member = zipfile.ZipInfo(name)
                    if failure == "symlink":
                        member.external_attr = (stat.S_IFLNK | 0o777) << 16
                    bundle.writestr(member, "package lib")
                    if failure == "duplicate":
                        with warnings.catch_warnings():
                            warnings.simplefilter("ignore")
                            bundle.writestr(member, "package changed")
                with self.assertRaises(deployment.GoDependencyError):
                    runner.go_zip_h1(archive.getvalue(), "github.com/google/uuid", "v1.2.3")

    def test_actual_nul_named_zip_rejects_matching_truncated_name_checksum_before_copy(self):
        with self.fixture() as (source, cache, root, prefix):
            module, version = "github.com/google/uuid", "v1.2.3"
            mod = self.cache_file(prefix, ".mod").read_bytes()
            content = b"package lib\n"
            name = module + "@" + version + "/lib.goXsuffix"
            archive = io.BytesIO()
            with zipfile.ZipFile(archive, "w") as bundle:
                bundle.writestr(module + "@" + version + "/go.mod", mod)
                bundle.writestr(name, content)
            raw = archive.getvalue()
            self.assertEqual(raw.count(name.encode()), 2)  # Local and central directory names.
            crafted = raw.replace(name.encode(), name.replace("Xsuffix", "\x00suffix").encode())
            with zipfile.ZipFile(io.BytesIO(crafted)) as bundle:
                member = bundle.infolist()[1]
                self.assertEqual(member.orig_filename, name.replace("Xsuffix", "\x00suffix"))
                self.assertEqual(member.filename, module + "@" + version + "/lib.go")
            self.cache_file(prefix, ".zip").write_bytes(crafted)
            truncated_hash = runner.go_h1([(module + "@" + version + "/go.mod", mod),
                                          (module + "@" + version + "/lib.go", content)])
            (source / "gitstore-api/go.sum").write_text(
                module + " " + version + " " + truncated_hash + "\n"
                + module + " " + version + "/go.mod " + runner.go_h1([("go.mod", mod)]) + "\n")
            with patch.object(deployment, "docker") as docker, \
                    self.assertRaisesRegex(deployment.GoDependencyError, "member name changed during interpretation"):
                runner.prepare(root, go_cache=cache)
            docker.assert_not_called()
            self.assertFalse(list((root / "image-context/source" / runner.GO_CACHE).rglob("*.zip")))

    @unittest.skipUnless(os.environ.get("ISOLATED_DEPLOYMENT_GO"), "explicit installed Go toolchain required")
    def test_real_go_compiles_using_only_owned_verified_download_files_offline(self):
        with self.fixture() as (_, cache, root, _):
            record = runner.prepare(root, go_cache=cache)
            source, _ = runner.snapshot(root, record)
            module_cache = root / "go-mod"
            (module_cache / "cache").mkdir(parents=True)
            shutil.copytree(source / runner.GO_CACHE / "download", module_cache / "cache/download")
            for name in ("tmp", "go-build"):
                (root / name).mkdir()
            before = [(source / "gitstore-api" / name).read_bytes() for name in ("go.mod", "go.sum")]
            env = {"PATH": "/usr/bin:/bin", "HOME": str(root / "home"), "TMPDIR": str(root / "tmp"),
                   "GOENV": "off", "GOTOOLCHAIN": "local", "GOWORK": "off", "GOPROXY": "off",
                   "GOSUMDB": "off", "GOMODCACHE": str(module_cache), "GOCACHE": str(root / "go-build"),
                   "GOFLAGS": "-mod=readonly -modcacherw", "CGO_ENABLED": "0"}
            result = subprocess.run([os.environ["ISOLATED_DEPLOYMENT_GO"], "build", "-trimpath",
                                     "-o", str(root / "compiled"), "."],
                                    cwd=source / "gitstore-api", env=env, capture_output=True, timeout=120)
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            self.assertEqual(before, [(source / "gitstore-api" / name).read_bytes() for name in ("go.mod", "go.sum")])
            runner.snapshot(root, record)

    def test_artifact_attestation_binds_owned_dependency_membership(self):
        with self.fixture() as (_, cache, root, _):
            record = runner.prepare(root, go_cache=cache)
            source, _ = runner.snapshot(root, record)
            artifacts = root / "artifacts"
            artifacts.mkdir()
            header = bytearray(64)
            header[:6] = b"\x7fELF\x02\x01"
            header[18:20] = (183).to_bytes(2, "little")
            for role in ("api", "cli", "git"):
                (artifacts / role).write_bytes(header + role.encode())
            (artifacts / runner.CAPABILITIES_TEST_ARTIFACT).write_bytes(header + b"integration")
            (artifacts / "go-toolchain").write_text("go version go1.27.2 linux/arm64")
            (artifacts / "rust-toolchain").write_text("rustc 1.99.1")
            runner.seal(source, artifacts)
            proof = json.loads((artifacts / "attestation.json").read_bytes())
            self.assertEqual(proof["goDependenciesSHA256"], record["goDependenciesSHA256"])
            proof["goDependenciesSHA256"] = "0" * 64
            archive = io.BytesIO()
            with tarfile.open(fileobj=archive, mode="w") as bundle:
                data = json.dumps(proof).encode()
                member = tarfile.TarInfo("attestation.json")
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))
            def docker(_root, *args, **kwargs):
                if args[0] == "build":
                    deployment.private_write(Path(args[args.index("--iidfile") + 1]), "sha256:" + "b" * 64)
                if args[:2] == ("container", "create"):
                    return b"c" * 64
                if args[0] == "cp":
                    return archive.getvalue()
                return b""
            with patch.object(runner, "cached_image", return_value={"Id": "sha256:" + "a" * 64,
                                                                   "Architecture": "arm64"}), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": False}}), \
                    patch.object(runner, "docker_attestation_archive", return_value=archive.getvalue()), \
                    patch.object(deployment, "docker", side_effect=docker), \
                    self.assertRaisesRegex(deployment.Refused, "artifact build attestation"):
                runner.build(root, record, "api", "rust", "python")
            self.assertNotIn("attestation", record)

    def test_artifact_attestation_rejects_tampered_integration_source_digest(self):
        with self.fixture() as (_, cache, root, _):
            record = runner.prepare(root, go_cache=cache)
            source, _ = runner.snapshot(root, record)
            artifacts = root / "artifacts"
            artifacts.mkdir()
            header = bytearray(64)
            header[:6] = b"\x7fELF\x02\x01"
            header[18:20] = (183).to_bytes(2, "little")
            for role in ("api", "cli", "git", runner.CAPABILITIES_TEST_ARTIFACT):
                (artifacts / role).write_bytes(header + role.encode())
            (artifacts / "go-toolchain").write_text("go version go1.27.2 linux/arm64")
            (artifacts / "rust-toolchain").write_text("rustc 1.99.1")
            runner.seal(source, artifacts)
            proof = json.loads((artifacts / "attestation.json").read_bytes())
            proof["integrationSourceSHA256"] = "0" * 64
            archive = io.BytesIO()
            with tarfile.open(fileobj=archive, mode="w") as bundle:
                data = json.dumps(proof).encode()
                member = tarfile.TarInfo("attestation.json")
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))

            def docker(_root, *args, **kwargs):
                if args[0] == "build":
                    deployment.private_write(Path(args[args.index("--iidfile") + 1]), "sha256:" + "b" * 64)
                if args[:2] == ("container", "create"):
                    return b"c" * 64
                if args[0] == "cp":
                    return archive.getvalue()
                return b""

            with patch.object(runner, "cached_image", return_value={"Id": "sha256:" + "a" * 64,
                                                                   "Architecture": "arm64"}), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": False}}), \
                    patch.object(runner, "docker_attestation_archive", return_value=archive.getvalue()), \
                    patch.object(deployment, "docker", side_effect=docker), \
                    self.assertRaisesRegex(deployment.Refused, "artifact build attestation"):
                runner.build(root, record, "api", "rust", "python")
            self.assertNotIn("attestation", record)


class CargoCacheTests(unittest.TestCase):
    def setUp(self):
        DeploymentTests.setUp(self)
        self.real_cargo = os.environ.get("ISOLATED_DEPLOYMENT_CARGO")
        self.real_rustup_home = os.environ.get("RUSTUP_HOME")
        self.rustup_home = self.root / "rustup-home"
        toolchain_bin = self.rustup_home / "toolchains/1.99.1-test-host/bin"
        toolchain_bin.mkdir(parents=True)
        cargo = toolchain_bin / "cargo"
        python_with_spaces = self.root / "Python interpreter with spaces"
        python_with_spaces.mkdir()
        self.mock_python = python_with_spaces / "python runner"
        self.mock_python.write_text("#!/bin/sh\nexec " + shlex.quote(sys.executable) + ' "$@"\n')
        self.mock_python.chmod(0o700)
        cargo_script = self.root / "mock-cargo.py"
        cargo_script.write_text(f"""
import json, os, sys, tarfile, tomllib
from pathlib import Path
if sys.argv[1:] == ["--version"]:
    print("cargo 1.99.1 (fixture)")
    raise SystemExit(0)
manifest = Path(sys.argv[sys.argv.index("--manifest-path") + 1])
destination = Path(sys.argv[-1])
destination.mkdir(parents=True)
packages = [package for package in tomllib.loads(manifest.with_name("Cargo.lock").read_text())["package"]
            if package.get("source", "").startswith("registry+")]
archives = Path(os.environ["CARGO_HOME"]) / "registry/cache/{runner.CARGO_INDEX}"
for package in packages:
    filename = package["name"] + "-" + package["version"] + ".crate"
    with tarfile.open(archives / filename, "r:gz") as crate:
        for member in crate:
            parts = Path(member.name).parts
            if len(parts) < 2 or parts[0] != filename[:-6] or not (member.isfile() or member.isdir()):
                raise SystemExit(3)
            output = destination.joinpath(*parts)
            if member.isdir():
                output.mkdir(parents=True, exist_ok=True)
            else:
                output.parent.mkdir(parents=True, exist_ok=True)
                with crate.extractfile(member) as source, output.open("xb") as target:
                    target.write(source.read())
                output.chmod(member.mode)
    (destination / filename[:-6] / ".cargo-checksum.json").write_text(
        json.dumps({{"files": {{}}, "package": package["checksum"]}}, sort_keys=True))
""")
        cargo.write_text("#!/bin/sh\nexec " + shlex.quote(str(self.mock_python)) + " "
                         + shlex.quote(str(cargo_script)) + ' "$@"\n')
        rustc = toolchain_bin / "rustc"
        rustc_script = self.root / "mock-rustc.py"
        rustc_script.write_text('import sys\nprint("rustc 1.99.1 (fixture)")\n')
        rustc.write_text("#!/bin/sh\nexec " + shlex.quote(str(self.mock_python)) + " "
                         + shlex.quote(str(rustc_script)) + ' "$@"\n')
        cargo.chmod(0o700)
        rustc.chmod(0o700)
        self.proxy_home = self.root / "user-home"
        self.proxy = self.proxy_home / ".cargo/bin/cargo"
        self.proxy.parent.mkdir(parents=True)
        self.proxy.write_text("not a toolchain executable")
        self.environment_patch = patch.dict(os.environ, {"RUSTUP_HOME": str(self.rustup_home),
                                                          "ISOLATED_DEPLOYMENT_CARGO": str(cargo)})
        self.environment_patch.start()

    def tearDown(self):
        self.environment_patch.stop()
        DeploymentTests.tearDown(self)

    def test_rustup_proxy_path_resolves_only_installed_pinned_toolchain_binaries(self):
        rustup_home = self.rustup_home
        with patch.dict(os.environ, {"RUSTUP_HOME": str(rustup_home), "PATH": str(self.proxy.parent)}, clear=True):
            cargo, rustc = runner.installed_rust_toolchain("1.99.1")
        self.assertEqual(cargo, rustup_home / "toolchains/1.99.1-test-host/bin/cargo")
        self.assertEqual(rustc, cargo.parent / "rustc")
        self.assertNotEqual(cargo, self.proxy)

    def test_explicit_custom_rustup_home_is_used_by_opt_in_fixture(self):
        cargo = self.rustup_home / "toolchains/1.99.1-test-host/bin/cargo"
        with self.fixture(real_toolchain=cargo, real_rustup_home=self.rustup_home) as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            _, manifest = runner.snapshot(root, record)
            self.assertEqual(manifest["cargoDependenciesSHA256"], record["cargoDependenciesSHA256"])

    def test_rustup_directory_permission_errors_are_distinct_and_sanitized(self):
        with patch.object(runner, "open_directory", side_effect=PermissionError("private-path")):
            with self.assertRaisesRegex(PermissionError, "Rustup home inspection permission denied") as error:
                runner.installed_rust_toolchain("1.99.1")
        self.assertNotIn("private-path", str(error.exception))
        with patch.object(runner, "open_directory", side_effect=[os.open(self.rustup_home, os.O_RDONLY),
                                                                 PermissionError("private-path")]):
            with self.assertRaisesRegex(PermissionError, "installed Rust toolchain inspection permission denied") as error:
                runner.installed_rust_toolchain("1.99.1")
        self.assertNotIn("private-path", str(error.exception))

    def test_tool_version_failures_distinguish_permission_execution_and_mismatch(self):
        env = {"HOME": str(self.root / "private-home"), "PATH": "/verified/toolchain/bin"}
        cases = [
            (subprocess.CompletedProcess([], 1, b"", b"operator-credential-marker"),
             deployment.CargoDependencyError, "pinned cargo version command failed"),
            (subprocess.CompletedProcess([], 1, b"", b"permission denied; operator-credential-marker"),
             PermissionError, "pinned cargo execution permission denied"),
            (FileNotFoundError("operator-credential-marker"), deployment.CargoDependencyError,
             "pinned cargo executable could not be started"),
        ]
        for outcome, error_type, message in cases:
            with self.subTest(outcome=type(outcome).__name__), \
                    patch.object(runner.subprocess, "run", side_effect=[outcome]), \
                    self.assertRaisesRegex(error_type, re.escape(message)) as error:
                runner.verify_tool_version(Path("/verified/toolchain/bin/cargo"), "cargo", "1.99.1", env)
            self.assertNotIn("operator-credential-marker", str(error.exception))

    @contextlib.contextmanager
    def fixture(self, archive_kind="normal", registry=None, missing_archives=(), real_toolchain=None,
                real_rustup_home=None):
        source = self.root / ("cargo-source-" + uuid.uuid4().hex)
        cache = self.root / ("cargo-registry-" + uuid.uuid4().hex)
        source.mkdir()
        cache.mkdir()
        packages = {
            "anyhow": b'[package]\nname="anyhow"\nversion="1.0.102"\nedition="2021"\n'
                      b'links="fixture_library"\nbuild="build.rs"\n'
                      b'[lib]\npath="src/lib.rs"\n',
            "itoa": b'[package]\nname="itoa"\nversion="1.0.18"\nedition="2021"\n[lib]\npath="src/lib.rs"\n',
        }
        crate_archives = {}
        for crate_name, manifest in packages.items():
            crate = io.BytesIO()
            prefix = crate_name + ("-1.0.102" if crate_name == "anyhow" else "-1.0.18")
            with tarfile.open(fileobj=crate, mode="w:gz") as bundle:
                entries = [(prefix + "/Cargo.toml", manifest),
                           (prefix + "/src/lib.rs", b"pub fn number() -> u32 { 1 }\n")]
                if crate_name == "anyhow":
                    entries.append((prefix + "/build.rs", b"fn main() {}\n"))
                    entries.append((prefix + "/bin/loom.sh", b"#!/bin/sh\nexit 0\n"))
                for name, data in entries:
                    member = tarfile.TarInfo("../private" if archive_kind == "traversal" else name)
                    member.size = len(data)
                    member.mode = 0o755 if name.endswith("/bin/loom.sh") else 0o644
                    if archive_kind == "noncanonical-mode" and name.endswith("/bin/loom.sh"):
                        member.mode = 0o750
                    if archive_kind == "restrictive-mode":
                        member.mode = 0o750 if name.endswith("/bin/loom.sh") else 0o640
                    if archive_kind == "setid":
                        member.mode |= 0o4000
                    if archive_kind == "symlink":
                        member.type, member.linkname, member.size = tarfile.SYMTYPE, "/outside-denied-resource", 0
                    bundle.addfile(member, None if member.issym() else io.BytesIO(data))
            crate_archives[crate_name] = crate.getvalue()
        pins = [{"name": "anyhow", "version": "1.0.102",
                 "checksum": hashlib.sha256(crate_archives["anyhow"]).hexdigest()},
                {"name": "itoa", "version": "1.0.18",
                 "checksum": hashlib.sha256(crate_archives["itoa"]).hexdigest()}]
        paths = sorted(["gitstore-git-service/Cargo.toml", "gitstore-git-service/Cargo.lock",
                        "gitstore-git-service/src/lib.rs", "rust-toolchain.toml",
                        "tests/integration/go.mod", "tests/integration/go.sum",
                        "tests/integration/capabilities_discovery_test.go",
                        "tests/integration/internal/await/await.go",
                        "shared/secretmaterial/go.mod", *runner.TOOLS])
        for relative in paths:
            target = source / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("fixture source")
        lock = 'version = 4\n[[package]]\nname="git-service"\nversion="0.1.0"\ndependencies=["anyhow","itoa"]\n'
        for pin in pins:
            lock += ('[[package]]\nname="' + pin["name"] + '"\nversion="' + pin["version"]
                     + '"\nsource="' + (registry or runner.CARGO_REGISTRY) + '"\nchecksum="' + pin["checksum"] + '"\n')
            record = {"name": pin["name"], "vers": pin["version"], "cksum": pin["checksum"],
                      "deps": [], "features": {}, "yanked": False}
            if pin["name"] == "anyhow":
                record["links"] = "ghp_fakeToken123456789"
            index = cache / "index" / runner.CARGO_INDEX / ".cache" / runner.cargo_index_path(pin["name"])
            index.parent.mkdir(parents=True, exist_ok=True)
            index.write_bytes(b"\x03\x02\x00\x00\x00etag: operator-credential-marker\0"
                              + pin["version"].encode() + b"\0" + json.dumps(record).encode() + b"\0")
        archive_root = cache / "cache" / runner.CARGO_INDEX
        archive_root.mkdir(parents=True)
        for pin in pins:
            if pin["name"] in missing_archives:
                continue
            archive = archive_root / (pin["name"] + "-" + pin["version"] + ".crate")
            archive.write_bytes(crate_archives[pin["name"]])
        archive = archive_root / "anyhow-1.0.102.crate"
        (cache / "credentials.toml").write_text("operator-credential-marker")
        (source / "gitstore-git-service/Cargo.lock").write_text(lock)
        (source / "gitstore-git-service/Cargo.toml").write_text(
            '[package]\nname="git-service"\nversion="0.1.0"\nedition="2021"\n'
            '[dependencies]\nanyhow="=1.0.102"\n[target."cfg(windows)".dependencies]\nitoa="=1.0.18"\n')
        (source / "gitstore-git-service/src/lib.rs").write_text("pub fn number() -> u32 { anyhow::number() }\n")
        (source / "rust-toolchain.toml").write_text('[toolchain]\nchannel="1.99.1"\n')
        environment = {}
        if real_toolchain:
            cargo = Path(real_toolchain).resolve()
            rustup_home = Path(real_rustup_home) if real_rustup_home else (
                Path(self.real_rustup_home) if self.real_rustup_home else cargo.parents[3])
            environment = {"RUSTUP_HOME": str(rustup_home), "ISOLATED_DEPLOYMENT_CARGO": str(cargo)}
        with patch.object(deployment, "REPO", source), patch.object(runner, "source_paths", return_value=paths), \
                patch.object(deployment, "command", return_value=b"1" * 40), patch.dict(os.environ, environment):
            yield source, cache, source / ".gitstore" / "fresh", archive, pins

    def test_vendor_is_reproducible_exact_owned_and_preserves_input(self):
        self.assertIn(" ", str(self.mock_python))
        with self.fixture() as (_, cache, root, _, pins):
            before = {str(p.relative_to(cache)): (p.read_bytes(), p.stat().st_ino)
                      for p in cache.rglob("*") if p.is_file()}
            real_run = subprocess.run
            observed_environment = []
            def sanitized_run(args, **kwargs):
                if (Path(str(args[0])).name in ("cargo", "rustc")
                        and (args[-1] == "--version" or len(args) > 1 and args[1] == "vendor")):
                    observed_environment.append((Path(str(args[0])), kwargs["env"]))
                    if len(args) > 1 and args[1] == "vendor":
                        self.assertEqual(kwargs["umask"], 0o022)
                return real_run(args, **kwargs)
            with patch.object(deployment, "docker") as docker:
                with patch.object(runner.subprocess, "run", side_effect=sanitized_run):
                    first = runner.prepare(root, cargo_cache=cache)
                    second = runner.prepare(root.with_name("second"), cargo_cache=cache)
                source, manifest = runner.snapshot(root, first)
                context = runner.build_archive(source, manifest)
            docker.assert_not_called()
            self.assertTrue(observed_environment)
            for executable, environment in observed_environment:
                self.assertIn("toolchains/1.99.1-test-host/bin", executable.as_posix())
                self.assertNotIn("RUSTUP_HOME", environment)
                self.assertNotEqual(environment["HOME"], str(Path.home()))
                self.assertTrue(environment["CARGO_HOME"].endswith("/.isolated-cargo-vendor-stage/cargo-home"))
            self.assertEqual(first["sourceSHA256"], second["sourceSHA256"])
            self.assertEqual(first["cargoDependenciesSHA256"], second["cargoDependenciesSHA256"])
            self.assertEqual(before, {str(p.relative_to(cache)): (p.read_bytes(), p.stat().st_ino)
                                      for p in cache.rglob("*") if p.is_file()})
            self.assertNotIn(b"operator-credential-marker", context)
            self.assertNotIn(b"ghp_fakeToken123456789", context)
            document = json.loads((source / runner.CARGO_CACHE / "manifest.json").read_bytes())
            self.assertEqual(document["packages"], pins)
            self.assertEqual(document["schemaVersion"], 2)
            self.assertFalse(any("/registry/" in item["path"] for item in document["files"]))
            self.assertTrue(any(item["path"].endswith(".cargo-checksum.json") for item in document["files"]))
            self.assertEqual(stat.S_IMODE(root.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE((root / "ownership.json").stat().st_mode), 0o600)

    def vendor_child_umasks(self, selectors, *, real=False):
        home = self.root / "umask-child-home"
        home.mkdir(mode=0o700)
        env = {"PATH": os.defpath, "HOME": str(home), "PYTHONDONTWRITEBYTECODE": "1"}
        if real:
            env["ISOLATED_DEPLOYMENT_CARGO"] = self.real_cargo
            env["RUSTUP_HOME"] = str(self.real_rustup_home or Path(self.real_cargo).resolve().parents[3])
        for mask in (0o077, 0o002):
            with self.subTest(umask=oct(mask)):
                result = subprocess.run([sys.executable, str(Path(__file__).resolve()), *selectors, "-q"],
                                        cwd=Path(__file__).resolve().parents[1], env=env, umask=mask,
                                        stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180)
                self.assertEqual(result.returncode, 0, result.stderr.decode())

    def test_mock_vendoring_is_portable_under_restrictive_and_group_writable_umasks(self):
        self.vendor_child_umasks([
            "CargoCacheTests.test_vendor_is_reproducible_exact_owned_and_preserves_input",
            "CargoCacheTests.test_executable_vendor_file_mode_is_preserved_in_snapshot_and_archive",
            "CargoCacheTests.test_owned_vendor_mutation_or_extra_files_prevent_build_before_docker",
        ])

    @unittest.skipUnless(os.environ.get("ISOLATED_DEPLOYMENT_CARGO"), "explicit installed Cargo toolchain required")
    def test_real_vendoring_is_portable_under_restrictive_and_group_writable_umasks(self):
        self.vendor_child_umasks(["CargoCacheTests.test_real_cargo_uses_owned_vendor_tree_offline"], real=True)

    def test_missing_locked_archives_are_explicit_and_never_partially_vendored(self):
        with self.fixture(missing_archives={"itoa"}) as (_, cache, root, _, pins):
            with self.assertRaisesRegex(deployment.CargoDependencyError,
                                        re.escape("required locked Cargo archives missing: itoa@1.0.18")):
                runner.prepare(root, cargo_cache=cache)
            self.assertEqual(deployment.load(root)["state"], "prepared")
            self.assertEqual(len(pins), 2)
            self.assertFalse((root / "image-context/source" / runner.CARGO_CACHE / "vendor").exists())

    def test_git_and_alternate_registries_fail_before_cache_reads_or_docker(self):
        for registry in ("git+https://private.invalid/repo", "registry+https://private.invalid/index"):
            with self.subTest(registry=registry), self.fixture(registry=registry) as (_, cache, root, _, _):
                original = runner.entry
                def entry(directory, relative):
                    self.assertNotEqual(directory, cache)
                    return original(directory, relative)
                with patch.object(runner, "entry", side_effect=entry), \
                        patch.object(deployment, "docker") as docker, \
                        self.assertRaisesRegex(deployment.CargoDependencyError, "registry dependencies"):
                    runner.prepare(root, cargo_cache=cache)
                docker.assert_not_called()

    def test_present_corrupt_archive_is_not_silently_marked_missing(self):
        with self.fixture() as (_, cache, root, archive, _):
            archive.write_bytes(b"changed archive")
            with self.assertRaisesRegex(deployment.CargoDependencyError, "checksum mismatch"):
                runner.prepare(root, cargo_cache=cache)
            self.assertEqual(deployment.load(root)["state"], "prepared")

    def test_unsafe_crate_members_are_rejected_even_with_matching_checksums(self):
        for kind in ("traversal", "symlink", "setid"):
            with self.subTest(kind=kind), self.fixture(archive_kind=kind) as (_, cache, root, _, _):
                with self.assertRaisesRegex(deployment.CargoDependencyError, "unsafe crate archive"):
                    runner.prepare(root, cargo_cache=cache)

    def test_missing_mismatched_or_private_index_metadata_is_rejected(self):
        for failure in ("missing", "checksum", "private", "format", "invalid-json", "invalid-deps"):
            with self.subTest(failure=failure), self.fixture() as (_, cache, root, _, pins):
                index = cache / "index" / runner.CARGO_INDEX / ".cache/it/oa/itoa"
                if failure == "missing":
                    index.unlink()
                elif failure == "format":
                    index.write_bytes(b"unsupported cache format")
                else:
                    record = {"name": "itoa", "vers": "1.0.18", "cksum": pins[1]["checksum"],
                              "deps": [], "features": {}, "yanked": False}
                    if failure == "checksum":
                        record["cksum"] = "2" * 64
                    else:
                        record["deps"] = [{"name": "private", "registry": "https://private.invalid/index"}]
                    if failure == "invalid-deps":
                        record["deps"] = [None]
                    data = b"invalid JSON" if failure == "invalid-json" else json.dumps(record).encode()
                    index.write_bytes(b"\x03\x02\x00\x00\x00etag: fixture\0"
                                      + b"1.0.18\0" + data + b"\0")
                with self.assertRaises(deployment.CargoDependencyError):
                    runner.prepare(root, cargo_cache=cache)

    def test_malformed_nested_metadata_and_credential_extras_never_enter_context(self):
        mutations = [
            {"yanked": {"password": "operator-credential-marker"}},
            {"yanked": 1},
            {"features": {"std": {"token": "operator-credential-marker"}}},
            {"features": {"std": ["https://operator-credential-marker@private.invalid"]}},
            {"features": {"std": ["operator-credential-marker"]}},
            {"features": {"https://private.invalid": []}},
            {"features": {"std": [True]}},
            {"features": {"std": ["a"] * 257}},
            {"features2": {"std": []}},
            {"v": True},
            {"links": {"secret": "operator-credential-marker"}},
            {"rust_version": "operator-credential-marker"},
            {"pubtime": {"secret": "operator-credential-marker"}},
            {"pubtime": "2026-99-99T99:99:99Z"},
            {"credentials": "operator-credential-marker"},
        ]
        dependency = {"name": "serde", "req": "^1.0", "optional": True, "default_features": False,
                      "features": [], "target": None, "kind": "normal"}
        mutations.extend({"deps": [{**dependency, **change}]} for change in [
            {"features": [{"token": "operator-credential-marker"}]},
            {"optional": "operator-credential-marker"},
            {"default_features": 1},
            {"public": {"token": "operator-credential-marker"}},
            {"kind": {"token": "operator-credential-marker"}},
            {"target": 'cfg(secret("operator-credential-marker"))'},
            {"target": "cfg(unix) ignored-private-data"},
            {"target": 'cfg(target_os = "https://private.invalid")'},
            {"req": "https://operator-credential-marker@private.invalid"},
            {"package": {"token": "operator-credential-marker"}},
            {"registry": "https://private.invalid/index"},
            {"credentials": "operator-credential-marker"},
        ])
        for mutation in mutations:
            with self.subTest(mutation=mutation), self.fixture() as (_, cache, root, _, pins):
                value = {"name": pins[0]["name"], "vers": pins[0]["version"], "cksum": pins[0]["checksum"],
                         "deps": [], "features": {}, "yanked": False, **mutation}
                index = cache / "index" / runner.CARGO_INDEX / ".cache/an/yh/anyhow"
                index.write_bytes(b"\x03\x02\x00\x00\x00etag: fixture\0"
                                  + b"1.0.102\0" + json.dumps(value).encode() + b"\0")
                with patch.object(deployment, "docker") as docker, \
                        self.assertRaises(deployment.CargoDependencyError) as error:
                    runner.prepare(root, cargo_cache=cache)
                self.assertNotIn("operator-credential-marker", str(error.exception))
                self.assertFalse((root / "image-context/source" / runner.CARGO_CACHE / "registry").exists())
                docker.assert_not_called()

    def test_supported_nested_schema_is_reconstructed_without_origin_metadata(self):
        pin = {"name": "anyhow", "version": "1.0.102", "checksum": "1" * 64}
        value = {"name": pin["name"], "vers": pin["version"], "cksum": pin["checksum"], "yanked": False,
                 "features": {"std": []}, "features2": {"default": ["dep:serde", "serde?/std"]}, "v": 2,
                 "links": "native_library", "rust_version": "1.99", "pubtime": "2026-12-30T00:00:00Z",
                 "deps": [{"name": "serde", "req": ">=1.0, <2.0", "optional": True, "default_features": False,
                           "features": ["std"], "kind": "normal", "package": None, "registry": None,
                           "target": 'cfg(all(unix, not(target_os = "macos")))', "public": False}]}
        data = b"\x03\x02\x00\x00\x00etag: operator-credential-marker\0"
        data += b"1.0.102\0" + json.dumps(value).encode() + b"\0"
        output = runner.cargo_index_records(data, [pin])
        reconstructed = json.loads(output[5:].split(b"\0")[2])
        self.assertNotIn("pubtime", reconstructed)
        self.assertNotIn("registry", reconstructed["deps"][0])
        self.assertNotIn("package", reconstructed["deps"][0])
        self.assertEqual(reconstructed["features2"], value["features2"])
        self.assertEqual(reconstructed["deps"][0]["target"], value["deps"][0]["target"])
        self.assertNotIn(b"operator-credential-marker", output)

    def test_duplicate_json_fields_and_excessive_records_are_rejected(self):
        pin = {"name": "anyhow", "version": "1.0.102", "checksum": "1" * 64}
        for body in (b'{"features":{},"features":{"token":"operator-credential-marker"}}',
                     b" " * ((1 << 20) + 1)):
            with self.subTest(size=len(body)), self.assertRaises(deployment.CargoDependencyError):
                runner.cargo_index_records(b"\x03\x02\x00\x00\x00etag: fixture\0"
                                           + b"1.0.102\0" + body + b"\0", [pin])

    def test_offline_build_reports_only_a_validated_locked_missing_crate(self):
        command = deployment.command
        with self.fixture() as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, _ = runner.snapshot(root, record)
            pins = runner.cargo_dependency_pins(source)
            trailer = b"The command '/bin/sh -c cargo build --release --offline --locked' returned a non-zero code: 101"
            diagnostics = [
                b"error: failed to download `itoa v1.0.18`\n\nCaused by:\n"
                b"  attempting to make an HTTP request, but --offline was specified",
                b"error: no matching package named `itoa` found\nlocation searched: crates.io index",
            ]
            for diagnostic in diagnostics:
                with self.subTest(diagnostic=diagnostic), \
                        patch.object(deployment.subprocess, "run", return_value=subprocess.CompletedProcess(
                            [], 1, diagnostic + b"\noperator-credential-marker\n" + trailer, b"")) as run, \
                        self.assertRaises(deployment.CargoDependencyError) as error:
                    command(["docker", "build", "--network=none", "--pull=false", "-"],
                            env={"DOCKER_BUILDKIT": "0"}, cargo_pins=pins)
                self.assertEqual(str(error.exception), "required offline Cargo crate missing: itoa@1.0.18")
                self.assertEqual(run.call_count, 1)

    def test_unknown_ambiguous_missing_crates_and_other_failures_are_not_misclassified(self):
        pins = [{"name": "itoa", "version": "1.0.18"}, {"name": "itoa", "version": "1.0.17"}]
        missing = b"error: failed to download `itoa v1.0.18`\n\nCaused by:\n"
        offline = b"  attempting to make an HTTP request, but --offline was specified"
        trailer = b"The command '/bin/sh -c cargo build --release --offline --locked' returned a non-zero code: 101"
        valid = missing + offline + b"\n" + trailer
        cases = [
            (valid.replace(b"v1.0.18", b"v1.0.19"), b"", deployment.Refused),
            (valid.replace(b"itoa", b"private-crate"), b"", deployment.Refused),
            (valid.replace(b"itoa", b"private/credential"), b"", deployment.Refused),
            (valid.replace(b"v1.0.18", b"v1.0.18;secret"), b"", deployment.Refused),
            (missing + offline, b"daemon unavailable; operator-credential-marker", deployment.Refused),
            (valid, b"daemon unavailable; operator-credential-marker", deployment.Refused),
            (b"error: compiler error\n" + valid, b"", deployment.Refused),
            (b"Error response from daemon: operator-credential-marker\n" + valid, b"", deployment.Refused),
            (b"error: no matching package named `itoa` found\nlocation searched: crates.io index\n" + trailer,
             b"", deployment.Refused),
            (b"error: compiler error; operator-credential-marker\n" + trailer, b"", deployment.Refused),
            (missing + b"  connection failed\n" + trailer, b"", deployment.Refused),
            (valid, b"permission denied; operator-credential-marker", PermissionError),
            (b"authorization denied; operator-credential-marker\n" + valid, b"", PermissionError),
        ]
        for output, stderr, expected in cases:
            with self.subTest(output=output), patch.object(deployment.subprocess, "run", return_value=
                    subprocess.CompletedProcess([], 1, output, stderr)) as run, \
                    self.assertRaises(expected) as error:
                deployment.command(["docker", "build", "--network=none", "--pull=false", "-"],
                                   env={"DOCKER_BUILDKIT": "0"}, cargo_pins=pins)
            self.assertNotIsInstance(error.exception, deployment.CargoDependencyError)
            self.assertNotIn("operator-credential-marker", str(error.exception))
            self.assertEqual(run.call_count, 1)
        with patch.object(deployment.subprocess, "run", return_value=subprocess.CompletedProcess([], 1, valid, b"")), \
                self.assertRaises(deployment.Refused) as error:
            deployment.command(["docker", "info"], env={"DOCKER_BUILDKIT": "0"}, cargo_pins=pins)
        self.assertNotIsInstance(error.exception, deployment.CargoDependencyError)

    def test_runner_build_passes_only_snapshot_lock_pins_to_diagnostics(self):
        command = deployment.command
        with self.fixture() as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, _ = runner.snapshot(root, record)
            pins = runner.cargo_dependency_pins(source)
            output = (b"error: failed to download `itoa v1.0.18`\n\nCaused by:\n"
                      b"  attempting to make an HTTP request, but --offline was specified\n"
                      b"The command '/bin/sh -c cargo build --release --offline --locked' returned a non-zero code: 101")
            def docker(_root, *args, **kwargs):
                self.assertEqual(args[0], "build")
                self.assertEqual(kwargs["cargo_pins"], pins)
                self.assertTrue(kwargs["offline_build"])
                return command(["docker", *args], env={"DOCKER_BUILDKIT": "0"}, cargo_pins=kwargs["cargo_pins"])
            with patch.object(runner, "cached_image", return_value={"Id": "sha256:" + "a" * 64,
                                                                   "Architecture": "arm64"}), \
                    patch.object(deployment, "docker", side_effect=docker) as mocked, \
                    patch.object(deployment.subprocess, "run", return_value=subprocess.CompletedProcess(
                        [], 1, b"operator-credential-marker\n" + output, b"")) as run, \
                    self.assertRaises(deployment.CargoDependencyError) as error:
                runner.build(root, record, "api", "rust", "python")
            self.assertEqual(str(error.exception), "required offline Cargo crate missing: itoa@1.0.18")
            self.assertEqual(mocked.call_count, 1)
            self.assertEqual(run.call_count, 1)
            self.assertNotIn("runnerImage", record)

    def test_symlinked_cache_root_index_and_archive_never_follow_targets(self):
        for failure in ("root", "index", "archive"):
            with self.subTest(failure=failure), self.fixture() as (_, cache, root, archive, _):
                if failure == "root":
                    link = cache.with_name(cache.name + "-link")
                    link.symlink_to(cache)
                    cache = link
                else:
                    target = archive if failure == "archive" else (
                        cache / "index" / runner.CARGO_INDEX / ".cache/an/yh/anyhow")
                    target.unlink()
                    target.symlink_to("/outside-denied-resource")
                with self.assertRaises((OSError, deployment.Refused)):
                    runner.prepare(root, cargo_cache=cache)

    def test_executable_vendor_file_mode_is_preserved_in_snapshot_and_archive(self):
        with self.fixture() as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, manifest = runner.snapshot(root, record)
            relative = next((source / runner.CARGO_CACHE / "vendor").rglob("loom.sh")).relative_to(source).as_posix()
            item = next(item for item in manifest["files"] if item["path"] == relative)
            self.assertEqual(item["mode"], "100755")
            self.assertEqual(stat.S_IMODE((source / relative).stat().st_mode), 0o755)
            with tarfile.open(fileobj=io.BytesIO(runner.build_archive(source, manifest))) as archive:
                self.assertEqual(archive.getmember("source/" + relative).mode, 0o755)

    def test_owned_restrictive_archive_modes_are_normalized_before_attestation(self):
        with self.fixture(archive_kind="restrictive-mode") as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, manifest = runner.snapshot(root, record)
            script = next((source / runner.CARGO_CACHE / "vendor").rglob("loom.sh"))
            package_manifest = script.parents[1] / "Cargo.toml"
            self.assertEqual(stat.S_IMODE(script.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE(package_manifest.stat().st_mode), 0o644)
            for path, mode in ((script, "100755"), (package_manifest, "100644")):
                item = next(item for item in manifest["files"] if item["path"] == path.relative_to(source).as_posix())
                self.assertEqual(item["mode"], mode)
            self.assertEqual(stat.S_IMODE(root.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE((root / "ownership.json").stat().st_mode), 0o600)

    def test_vendor_byte_bound_admits_exact_limit_and_rejects_one_byte_less(self):
        with self.fixture() as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, _ = runner.snapshot(root, record)
            size = sum(path.stat().st_size for path in (source / runner.CARGO_CACHE / "vendor").rglob("*")
                       if path.is_file())
            with patch.object(runner, "VENDOR_BYTES_LIMIT", size):
                runner.prepare(root.with_name("at-limit"), cargo_cache=cache)
            with patch.object(runner, "VENDOR_BYTES_LIMIT", size - 1), \
                    self.assertRaisesRegex(deployment.CargoDependencyError, "Cargo vendor membership exceeds bound"):
                runner.prepare(root.with_name("oversize"), cargo_cache=cache)

    def test_normalization_rejects_symlink_setid_special_files_and_hardlinks(self):
        source = self.root / "normalize-source"
        vendor = source / runner.CARGO_CACHE / "vendor" / "crate"
        vendor.mkdir(parents=True)
        for kind in ("symlink", "setid", "fifo", "hardlink"):
            with self.subTest(kind=kind):
                target = vendor / kind
                if kind == "symlink":
                    target.symlink_to("absent")
                elif kind == "fifo":
                    os.mkfifo(target)
                else:
                    target.write_bytes(b"public")
                    if kind == "setid":
                        target.chmod(0o4644)
                    else:
                        os.link(target, vendor / "second-link")
                with patch.object(runner.os, "fchmod") as chmod, self.assertRaises(deployment.CargoDependencyError):
                    runner.normalize_cargo_vendor_file(source, target.relative_to(source).as_posix())
                chmod.assert_not_called()

    def test_normalization_does_not_follow_a_file_swapped_to_a_symlink(self):
        source = self.root / "normalize-source"
        vendor = source / runner.CARGO_CACHE / "vendor" / "crate"
        vendor.mkdir(parents=True)
        target = vendor / "public-file"
        target.write_bytes(b"public")
        outside = self.root / "not-vendored"
        outside.write_bytes(b"keep")
        outside.chmod(0o600)
        original_open = os.open
        def replace_before_open(path, flags, *args, **kwargs):
            if path == target.name and flags & os.O_NOFOLLOW:
                target.unlink()
                target.symlink_to(outside)
            return original_open(path, flags, *args, **kwargs)
        with patch.object(runner.os, "open", side_effect=replace_before_open), \
                patch.object(runner.os, "fchmod") as chmod, self.assertRaises(OSError):
            runner.normalize_cargo_vendor_file(source, target.relative_to(source).as_posix())
        chmod.assert_not_called()
        self.assertEqual(outside.read_bytes(), b"keep")
        self.assertEqual(stat.S_IMODE(outside.stat().st_mode), 0o600)

    def test_owned_vendor_mutation_or_extra_files_prevent_build_before_docker(self):
        for change in ("modified", "extra", "removed", "mode", "setid", "noncanonical-mode", "symlink", "fifo"):
            with self.subTest(change=change), self.fixture() as (_, cache, root, _, _):
                record = runner.prepare(root, cargo_cache=cache)
                owned = root / "image-context/source" / runner.CARGO_CACHE
                if change == "extra":
                    (owned / "unrelated-private-data").write_text("private")
                else:
                    vendored = next((owned / "vendor").rglob("loom.sh"))
                    if change == "mode":
                        vendored.chmod(0o644)
                    elif change == "setid":
                        vendored.chmod(0o4755)
                    elif change == "noncanonical-mode":
                        vendored.chmod(0o750)
                    elif change == "symlink":
                        vendored.unlink()
                        vendored.symlink_to("missing")
                    elif change == "fifo":
                        vendored.unlink()
                        os.mkfifo(vendored)
                    else:
                        vendored.unlink() if change == "removed" else vendored.write_bytes(b"changed")
                with patch.object(deployment, "docker") as docker, \
                        self.assertRaises((deployment.Refused, OSError)):
                    runner.build(root, record, "api", "rust", "python")
                docker.assert_not_called()

    def test_artifact_attestation_binds_exact_cargo_vendor_tree(self):
        with self.fixture() as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, _ = runner.snapshot(root, record)
            artifacts = root / "artifacts"
            artifacts.mkdir()
            header = bytearray(64)
            header[:6] = b"\x7fELF\x02\x01"
            header[18:20] = (183).to_bytes(2, "little")
            for role in ("api", "cli", "git"):
                (artifacts / role).write_bytes(header + role.encode())
            (artifacts / runner.CAPABILITIES_TEST_ARTIFACT).write_bytes(header + b"integration")
            (artifacts / "go-toolchain").write_text("go version go1.27.2 linux/arm64")
            (artifacts / "rust-toolchain").write_text("rustc 1.99.1")
            runner.seal(source, artifacts)
            proof = json.loads((artifacts / "attestation.json").read_bytes())
            self.assertEqual(proof["cargoDependenciesSHA256"], record["cargoDependenciesSHA256"])
            proof["cargoDependenciesSHA256"] = "0" * 64
            archive = io.BytesIO()
            with tarfile.open(fileobj=archive, mode="w") as bundle:
                data = json.dumps(proof).encode()
                member = tarfile.TarInfo("attestation.json")
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))
            def docker(_root, *args, **kwargs):
                if args[0] == "build":
                    deployment.private_write(Path(args[args.index("--iidfile") + 1]), "sha256:" + "b" * 64)
                if args[:2] == ("container", "create"):
                    return b"c" * 64
                if args[0] == "cp":
                    return archive.getvalue()
                return b""
            with patch.object(runner, "cached_image", return_value={"Id": "sha256:" + "a" * 64,
                                                                   "Architecture": "arm64"}), \
                    patch.object(runner, "inspect_runner", return_value={"State": {"Running": False}}), \
                    patch.object(runner, "docker_attestation_archive", return_value=archive.getvalue()), \
                    patch.object(deployment, "docker", side_effect=docker), \
                    self.assertRaisesRegex(deployment.Refused, "artifact build attestation"):
                runner.build(root, record, "api", "rust", "python")
            self.assertNotIn("attestation", record)

    @unittest.skipUnless(os.environ.get("ISOLATED_DEPLOYMENT_CARGO"), "explicit installed Cargo toolchain required")
    def test_real_cargo_uses_owned_vendor_tree_offline(self):
        cargo = Path(self.real_cargo).resolve()
        with self.fixture(real_toolchain=cargo) as (_, cache, root, _, _):
            record = runner.prepare(root, cargo_cache=cache)
            source, _ = runner.snapshot(root, record)
            self.assertEqual(stat.S_IMODE(root.stat().st_mode), 0o700)
            self.assertEqual(stat.S_IMODE((root / "ownership.json").stat().st_mode), 0o600)
            for path in (source / runner.CARGO_CACHE / "vendor").rglob("*"):
                if path.is_file():
                    self.assertIn(stat.S_IMODE(path.stat().st_mode), (0o644, 0o755))
            home = root / "cargo-home"
            home.mkdir()
            shutil.copytree(source / runner.CARGO_CACHE / "vendor", home / "vendor")
            shutil.copy(source / runner.CARGO_CACHE / "config.toml", home / "config.toml")
            (root / "cargo-tmp").mkdir()
            env = {"PATH": str(cargo.parent) + ":/usr/bin:/bin", "HOME": str(root / "home"),
                   "TMPDIR": str(root / "cargo-tmp"), "CARGO_HOME": str(home),
                   "CARGO_TARGET_DIR": str(root / "target"), "CARGO_NET_OFFLINE": "true"}
            result = subprocess.run([str(cargo), "build", "--lib", "--offline", "--locked"],
                                    cwd=source / "gitstore-git-service", env=env,
                                    capture_output=True, timeout=120)
            self.assertEqual(result.returncode, 0, result.stderr.decode())
            runner.snapshot(root, record)


class CreationTests(unittest.TestCase):
    setUp = DeploymentTests.setUp
    tearDown = DeploymentTests.tearDown

    def configure(self):
        self.record.update(mode="linux-runner", state="prepared", runner=None, export=None, network=None, volume=None,
                           image="sha256:" + "a" * 64, runnerImage="sha256:" + "b" * 64,
                           sourceSHA256="c" * 64, ports=list(range(20000, 20010)))
        for name, field in (("scylla", "storage"), ("runtime", "runtimeStorage")):
            (self.root / name).mkdir(mode=0o700)
            info = (self.root / name).stat()
            self.record[field] = [info.st_dev, info.st_ino]
        (self.root / "scylla/keep-data").write_bytes(b"existing fixture data")
        deployment.save(self.root, self.record)

    def arguments(self, key):
        name = deployment.creation_name(self.record, key)
        if key == "volume":
            return ["volume", "create", "--driver", "local",
                    "--label", deployment.LABEL + "=" + self.record["owner"], name]
        if key == "network":
            return ["network", "create", "--driver", "bridge", "--internal",
                    "--label", deployment.LABEL + "=" + self.record["owner"], name]
        args = ["container", "create", "--name", name, "--label", deployment.LABEL + "=" + self.record["owner"]]
        if key == "container":
            return [*args, "--network", self.record["network"], "--user", "0:0", "--mount",
                    f"type=volume,source={self.record['volume']},target=/var/lib/scylla", "--pull", "never",
                    self.record["image"], "--developer-mode=1", "--overprovisioned=1", "--smp=1", "--memory=2G"]
        args += ["--label", runner.ROLE_LABEL + "=" + ("runtime" if key == "runner" else "export"), "--read-only"]
        if key == "export":
            return [*args, "--network", "none", "--pull", "never", self.record["runnerImage"]]
        args += ["--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user",
                 str(os.getuid()) + ":" + str(os.getgid()), "--network", self.record["network"], "--mount",
                 f"type=bind,source={self.root / 'runtime'},target={runner.IMAGE_ROOT / '.gitstore'}"]
        return [*args, "--pull", "never", self.record["runnerImage"], "--root",
                str(runner.IMAGE_ROOT / ".gitstore" / ("runtime-" + self.record["owner"]))]

    def create(self, key):
        validate = {"volume": deployment.inspect_volume, "network": deployment.inspect_network,
                    "container": deployment.inspect_container,
                    "runner": runner.inspect_runner,
                    "export": lambda root, record: runner.inspect_runner(root, record, "export")}[key]
        return deployment.create_owned(self.root, self.record, key, self.arguments(key), validate)

    class Engine:
        def __init__(self, test):
            self.test = test
            self.items = {"network": {}, "container": {}, "volume": {}}
            self.loss = set()
            self.hidden_once = set()
            self.removals = []
            self.remove_loss = set()
            self.counter = 0
        def __call__(self, root, *args, **kwargs):
            kind, operation = args[:2]
            if operation == "ls":
                selector = args[args.index("--filter") + 1]
                if selector in self.hidden_once:
                    self.hidden_once.remove(selector)
                    return b""
                values = [identifier for identifier, item in self.items[kind].items()
                          if (selector == "id=" + identifier or selector.startswith("name=")
                              and re.fullmatch(selector[5:], item["Name"]))]
                return "\n".join(values).encode()
            if operation == "create":
                name = args[-1] if kind in ("network", "volume") else args[args.index("--name") + 1]
                if any(item["Name"].lstrip("/") == name for item in self.items[kind].values()):
                    raise deployment.Refused("synthetic deterministic-name conflict")
                key = (kind if kind in ("network", "volume") else "export" if name.endswith("-export")
                       else "runner" if name.endswith("-runtime") else "container")
                durable = deployment.load(root)
                self.test.assertEqual(durable["creationIntents"][key]["state"], "pending")
                self.test.assertIsNone(durable[key])
                labels = {}
                for index, value in enumerate(args):
                    if value == "--label":
                        label, content = args[index + 1].split("=", 1)
                        labels[label] = content
                self.counter += 1
                identifier = name if kind == "volume" else f"{self.counter:064x}"
                if kind == "volume":
                    item = {"Name": name, "Driver": "local", "Scope": "local", "Labels": labels, "Options": None}
                elif kind == "network":
                    item = {"Id": identifier, "Name": name, "Labels": labels, "Driver": "bridge",
                            "Internal": "--internal" in args, "Containers": {}}
                else:
                    image = self.test.record["image"] if key == "container" else self.test.record["runnerImage"]
                    labels.update({runner.SOURCE_LABEL: self.test.record["sourceSHA256"]} if key != "container" else {})
                    mode = args[args.index("--network") + 1]
                    mounts, bindings = [], {}
                    for index, value in enumerate(args):
                        if value == "--mount":
                            mount = dict(part.split("=", 1) for part in args[index + 1].split(","))
                            entry = {"Type": mount["type"], "Source": mount["source"],
                                     "Destination": mount["target"], "RW": True}
                            if mount["type"] == "volume":
                                entry["Name"] = mount["source"]
                            mounts.append(entry)
                        if value == "--publish":
                            host, port, target = args[index + 1].split(":")
                            bindings[target + "/tcp"] = [{"HostIp": host, "HostPort": port}]
                    item = {"Id": identifier, "Name": "/" + name, "Image": image, "State": {"Running": False},
                            "Config": {"Image": image, "Labels": labels, "Cmd": list(args[args.index(image) + 1:]),
                                       "User": args[args.index("--user") + 1] if "--user" in args else "0:0"},
                            "HostConfig": {"NetworkMode": mode, "Privileged": False, "PidMode": "",
                                           "ReadonlyRootfs": "--read-only" in args, "PortBindings": bindings,
                                           "CapDrop": ["ALL"] if "--cap-drop" in args else [],
                                           "SecurityOpt": ["no-new-privileges"] if "--security-opt" in args else []},
                            "Mounts": mounts, "NetworkSettings": {
                                "Networks": {"owned": {"NetworkID": mode}} if mode != "none" else {},
                                "Ports": bindings}}
                self.items[kind][identifier] = item
                if key in self.loss:
                    self.loss.remove(key)
                    raise deployment.Refused("synthetic response lost after successful creation")
                return identifier.encode()
            if operation == "inspect":
                return json.dumps([self.items[kind][args[2]]]).encode()
            if operation == "kill":
                self.test.assertEqual(args[2], "--signal=TERM")
                identifier = args[3]
                self.items[kind][identifier]["State"]["Running"] = False
                for network in self.items["network"].values():
                    network["Containers"].pop(identifier, None)
                return b""
            if operation == "rm":
                identifier = args[2]
                self.test.assertNotIn("--force", args)
                self.items[kind].pop(identifier)
                for network in self.items["network"].values():
                    network["Containers"].pop(identifier, None)
                self.removals.append((kind, identifier))
                if identifier in self.remove_loss:
                    self.remove_loss.remove(identifier)
                    raise deployment.Refused("synthetic response lost after removal")
                return b""
            raise AssertionError("unexpected synthetic Docker operation")

    @contextlib.contextmanager
    def network_start(self, non_internal=False, real_export=False, different_proof=False,
                      wrong_label=False, running_export=False):
        self.configure()
        manifest, proof = start_attestation(self.record)
        self.record["attestation"] = copy.deepcopy(proof)
        if different_proof:
            proof["artifacts"]["git"]["sha256"] = "1" * 64
        deployment.save(self.root, self.record)
        engine = self.Engine(self)
        calls = []
        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w") as bundle:
            data = json.dumps(proof).encode()
            member = tarfile.TarInfo("attestation.json")
            member.size = len(data)
            bundle.addfile(member, io.BytesIO(data))

        def docker(root, *args, **kwargs):
            calls.append(args)
            if args[0] == "cp":
                return archive.getvalue()
            if args[:2] == ("container", "start"):
                item = engine.items["container"][args[2]]
                item["State"]["Running"] = True
                network = item["HostConfig"]["NetworkMode"]
                engine.items["network"][network]["Containers"][args[2]] = {}
                return b""
            if args[:2] == ("container", "exec"):
                return b""
            result = engine(root, *args, **kwargs)
            if running_export and args[:2] == ("container", "create"):
                name = args[args.index("--name") + 1]
                if name.endswith("-export"):
                    engine.items["container"][result.decode()]["State"]["Running"] = True
            if non_internal and args[:2] == ("network", "create"):
                engine.items["network"][result.decode()]["Internal"] = False
            return result

        images = {
            self.record["runnerImage"]: {"Id": self.record["runnerImage"],
                                         "Architecture": "arm64",
                                         "Config": {"Labels": {runner.SOURCE_LABEL: self.record["sourceSHA256"]}}},
            "cached-scylla": {"Id": self.record["image"]},
        }
        if wrong_label:
            images[self.record["runnerImage"]]["Config"]["Labels"][runner.SOURCE_LABEL] = "0" * 64
        processes = [{"executable": role, "state": "live"} for role in ("api", "api", "git", "python")]
        with patch.object(deployment.importlib.util, "spec_from_file_location", return_value=Mock()), \
                patch.object(deployment.importlib.util, "module_from_spec", return_value=runner), \
                patch.dict(sys.modules, {deployment.__name__: deployment}), \
                patch.object(sys, "argv", ["isolated-deployment.py", "up", "--root", str(self.root),
                                           "--scylla-image", "cached-scylla"]), \
                patch.object(deployment, "docker", side_effect=docker), \
                patch.object(runner, "docker_attestation_archive",
                             side_effect=lambda root, identifier: docker(
                                 root, "cp", identifier + ":/opt/fixture/artifacts/attestation.json", "-")), \
                patch.object(deployment, "reserve_ports", return_value=(list(range(20000, 20010)), [])), \
                patch.object(runner, "snapshot", return_value=(None, manifest)), \
                (contextlib.nullcontext() if real_export else
                 patch.object(runner, "export_attestation", return_value=proof)), \
                (contextlib.nullcontext() if real_export else patch.object(runner, "remove_export")), \
                patch.object(runner, "cached_image", side_effect=lambda root, name: images[name]), \
                patch.object(runner, "control", return_value={"state": "started-unqualified",
                                                              "processes": processes, "gitReady": True}):
            yield engine, calls

    def test_main_creates_verified_internal_network_before_both_containers(self):
        with self.network_start() as (engine, calls):
            deployment.main()
        record = deployment.load(self.root)
        network = record["network"]
        create_network = next(i for i, call in enumerate(calls) if call[:2] == ("network", "create"))
        network_call = calls[create_network]
        self.assertIn("--internal", network_call)
        self.assertEqual(network_call[network_call.index("--driver") + 1], "bridge")
        verify_network = next(i for i, call in enumerate(calls)
                              if i > create_network and call == ("network", "inspect", network))
        creates = [(i, call) for i, call in enumerate(calls) if call[:2] == ("container", "create")]
        self.assertEqual(len(creates), 2)
        self.assertTrue(all(verify_network < i for i, _ in creates))
        self.assertEqual(set(engine.items["container"]), {record["container"], record["runner"]})
        for _, call in creates:
            self.assertEqual(call[call.index("--network") + 1], network)
            self.assertNotIn("--publish", call)
            self.assertNotIn("-p", call)
            self.assertEqual(call[call.index("--pull") + 1], "never")
        runtime = creates[1][1]
        self.assertEqual(runtime[runtime.index("--name") + 1], record["name"] + "-runtime")
        self.assertEqual(runtime[runtime.index("--user") + 1], f"{os.getuid()}:{os.getgid()}")
        self.assertIn("--read-only", runtime)
        self.assertEqual(runtime[runtime.index("--cap-drop") + 1], "ALL")
        self.assertEqual(runtime[runtime.index("--security-opt") + 1], "no-new-privileges")
        self.assertEqual([runtime[i + 1] for i, arg in enumerate(runtime) if arg == "--mount"],
                         [f"type=bind,source={self.root / 'runtime'},target={runner.IMAGE_ROOT / '.gitstore'}"])
        self.assertEqual(record["state"], "started-unqualified")
        for key in ("volume", "network", "container", "runner"):
            self.assertEqual(record["creationIntents"][key]["state"], "recorded")

    def test_main_rejects_non_internal_network_before_container_creation(self):
        with self.network_start(non_internal=True) as (engine, calls):
            with self.assertRaises(deployment.AmbiguousCreation):
                deployment.main()
        record = deployment.load(self.root)
        self.assertTrue(any(call[:2] == ("network", "inspect") for call in calls))
        self.assertFalse(any(call[:2] == ("container", "create") for call in calls))
        self.assertFalse(engine.items["container"])
        self.assertIsNone(record["network"])
        self.assertEqual(record["creationIntents"]["network"]["state"], "pending")

    def test_main_rejects_root_runtime_uid_before_any_creation(self):
        actual_start = runner.start

        def start_as_root(*args):
            root_os = Mock(wraps=os)
            root_os.getuid.return_value = 0
            with patch.object(runner, "os", root_os):
                return actual_start(*args)

        with self.network_start(real_export=True) as (engine, calls), \
                patch.object(runner, "start", side_effect=start_as_root) as start:
            with self.assertRaisesRegex(deployment.Refused, "non-root host UID"):
                deployment.main()
            start.assert_called_once()
            runner.cached_image.assert_not_called()
            runner.snapshot.assert_not_called()
        self.assertEqual(calls, [])
        self.assertTrue(all(not items for items in engine.items.values()))
        record = deployment.load(self.root)
        self.assertFalse(record.get("creationIntents"))
        self.assertEqual(record["state"], "prepared")

    def test_attestation_capture_bounds_and_redacts_child_output(self):
        real_popen = subprocess.Popen
        commands = (
            ("import sys; sys.stdout.buffer.write(b'x' * (2 << 20))", 2 << 20, None),
            ("import sys; sys.stdout.buffer.write(b'x' * ((2 << 20) + 1))", None, "exceeds bound"),
            ("import sys; sys.stderr.write('private-child-output'); sys.exit(1)", None, "command failed: docker"),
        )
        for program, size, error in commands:
            with self.subTest(error=error), \
                    patch.object(deployment, "load", return_value={"daemon": {}}), \
                    patch.object(deployment, "daemon_configuration", return_value={"id": "daemon"}), \
                    patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                    patch.object(deployment, "environment", return_value={}), \
                    patch.object(deployment, "command", return_value=b"daemon\n"), \
                    patch.object(runner.subprocess, "Popen",
                                 side_effect=lambda args, **kwargs: real_popen(
                                     [sys.executable, "-c", program], **kwargs)):
                if error is None:
                    self.assertEqual(len(runner.docker_attestation_archive(self.root, "a" * 64)), size)
                else:
                    with self.assertRaisesRegex(deployment.Refused, error) as raised:
                        runner.docker_attestation_archive(self.root, "a" * 64)
                    self.assertNotIn("private-child-output", str(raised.exception))

    def test_attestation_capture_timeout_kills_only_its_child(self):
        real_popen = subprocess.Popen
        children = []

        def launch(args, **kwargs):
            child = real_popen([sys.executable, "-c", "import time; time.sleep(60)"], **kwargs)
            children.append(child)
            return child

        with patch.object(deployment, "load", return_value={"daemon": {}}), \
                patch.object(deployment, "daemon_configuration", return_value={"id": "daemon"}), \
                patch.object(deployment, "pinned_socket_identity", return_value=(1, 2)), \
                patch.object(deployment, "environment", return_value={}), \
                patch.object(deployment, "command", return_value=b"daemon\n"), \
                patch.object(runner.subprocess, "Popen", side_effect=launch), \
                patch.object(runner.select, "select", return_value=([], [], [])):
            with self.assertRaisesRegex(deployment.Refused, "timed out"):
                runner.docker_attestation_archive(self.root, "a" * 64)
        self.assertEqual(len(children), 1)
        self.assertIsNotNone(children[0].poll())
        self.assertTrue(children[0].stdout.closed)

    def test_attestation_capture_failure_retains_owned_export(self):
        with self.network_start(real_export=True) as (engine, calls), \
                patch.object(runner, "docker_attestation_archive",
                             side_effect=deployment.Refused("artifact attestation archive exceeds bound")):
            with self.assertRaisesRegex(deployment.Refused, "exceeds bound"):
                deployment.main()
        record = deployment.load(self.root)
        self.assertEqual(record["creationIntents"]["export"]["state"], "recorded")
        self.assertEqual(set(engine.items["container"]), {record["export"]})
        self.assertFalse(any(call[:2] in (("container", "rm"), ("container", "start"),
                                          ("volume", "create")) for call in calls))

    def test_main_rejects_mismatched_image_attestation_before_runtime_creation(self):
        with self.network_start(real_export=True, different_proof=True) as (engine, calls):
            with self.assertRaisesRegex(deployment.Refused, "attestation differs from receipt"):
                deployment.main()
        creates = [call for call in calls if call[1:2] == ("create",)]
        self.assertEqual(len(creates), 1)
        self.assertEqual(creates[0][creates[0].index("--name") + 1], self.record["name"] + "-export")
        self.assertFalse(any(call[:2] == ("container", "start") for call in calls))
        record = deployment.load(self.root)
        self.assertEqual(record["creationIntents"]["export"]["state"], "recorded")
        self.assertEqual(set(engine.items["container"]), {record["export"]})

    def test_main_binds_stopped_export_before_creating_runtime_resources(self):
        with self.network_start(real_export=True) as (engine, calls):
            deployment.main()
        record = deployment.load(self.root)
        export_create = next(i for i, call in enumerate(calls)
                             if call[:2] == ("container", "create")
                             and call[call.index("--name") + 1].endswith("-export"))
        export_id = record["creationIntents"]["export"]["id"]
        export_remove = calls.index(("container", "rm", export_id))
        volume_create = next(i for i, call in enumerate(calls) if call[:2] == ("volume", "create"))
        self.assertLess(export_create, export_remove)
        self.assertLess(export_remove, volume_create)
        self.assertFalse(any(call == ("container", "start", export_id) for call in calls))
        self.assertEqual(record["creationIntents"]["export"]["state"], "removed")
        self.assertEqual(set(engine.items["container"]), {record["container"], record["runner"]})
        self.assertEqual(record["state"], "started-unqualified")

    def test_main_rejects_wrong_image_label_before_any_creation(self):
        with self.network_start(real_export=True, wrong_label=True) as (engine, calls):
            with self.assertRaisesRegex(deployment.Refused, "image identity or source label"):
                deployment.main()
        self.assertFalse(any(call[1:2] == ("create",) for call in calls))
        self.assertTrue(all(not items for items in engine.items.values()))

    def test_main_refuses_running_export_without_copying_or_starting_runtime(self):
        with self.network_start(real_export=True, running_export=True) as (engine, calls):
            with self.assertRaisesRegex(deployment.Refused, "export container must remain stopped"):
                deployment.main()
        record = deployment.load(self.root)
        self.assertEqual(record["creationIntents"]["export"]["state"], "recorded")
        self.assertEqual(set(engine.items["container"]), {record["export"]})
        self.assertFalse(any(call[0] == "cp" or call[:2] == ("container", "start") for call in calls))
        self.assertFalse(any(call[:2] == ("container", "rm") for call in calls))

    def test_main_rejects_legacy_native_receipt_before_docker_or_native_start(self):
        with self.network_start() as (_, calls):
            self.record["mode"] = "native"
            deployment.save(self.root, self.record)
            with patch.object(deployment, "start") as native_start:
                with self.assertRaisesRegex(deployment.Refused, "native receipts"):
                    deployment.main()
                native_start.assert_not_called()
        self.assertEqual(calls, [])

    def test_lost_network_response_is_durable_and_down_recovers_without_data_loss(self):
        self.configure()
        engine = self.Engine(self)
        engine.loss.add("network")
        with patch.object(deployment, "docker", side_effect=engine):
            with self.assertRaises(deployment.AmbiguousCreation):
                deployment.create_network(self.root, self.record)
            durable = deployment.load(self.root)
            self.assertIsNone(durable["network"])
            self.assertEqual(runner.status(self.root, durable)["pendingCreations"], ["network"])
            runner.stop(self.root, durable, True)
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(len(engine.removals), 1)
        self.assertEqual((self.root / "scylla/keep-data").read_bytes(), b"existing fixture data")
        self.assertEqual(deployment.load(self.root)["state"], "stopped")

    def test_lost_container_and_runner_responses_recover_partial_startup(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            self.create("volume")
            self.create("network")
            engine.loss.add("container")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("container")
            runner.recover_creations(self.root, self.record)
            container = self.record["container"]
            volume = self.record["volume"]
            self.assertIn(volume, engine.items["volume"])
            engine.items["container"][container]["State"]["Running"] = True
            engine.items["network"][self.record["network"]]["Containers"][container] = {}
            engine.loss.add("runner")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("runner")
            durable = deployment.load(self.root)
            runner.stop(self.root, durable, True)
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(len(engine.removals), 3)
        self.assertIn(volume, engine.items["volume"])
        self.assertEqual(deployment.load(self.root)["volume"], volume)
        self.assertEqual((self.root / "scylla/keep-data").read_bytes(), b"existing fixture data")

    def test_lost_export_response_is_recoverable_by_verified_cleanup(self):
        self.configure()
        engine = self.Engine(self)
        engine.loss.add("export")
        with patch.object(deployment, "docker", side_effect=engine):
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("export")
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(len(engine.removals), 1)

    def test_absent_pending_create_is_retained_without_replay(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            engine.items["network"].clear()  # No committed resource is visible.
            with self.assertRaises(deployment.AmbiguousCreation):
                runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(engine.counter, 1)
        self.assertFalse(engine.removals)
        self.assertEqual(deployment.load(self.root)["creationIntents"]["network"]["state"], "pending")

    def test_stop_preserves_absent_pending_intent_without_creation_or_stopped_state(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine) as docker:
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            engine.items["network"].clear()
            before = deployment.load(self.root)
            docker.reset_mock()
            with self.assertRaisesRegex(deployment.AmbiguousCreation, "pending creation is not visible"):
                runner.stop(self.root, deployment.load(self.root), False)
            self.assertTrue(docker.call_args_list)
            self.assertTrue(all(call.args[2] == "ls" for call in docker.call_args_list))
        self.assertEqual(engine.counter, 1)
        self.assertFalse(engine.removals)
        self.assertEqual(deployment.load(self.root), before)
        self.assertEqual(before["creationIntents"]["network"]["state"], "pending")
        self.assertNotEqual(before["state"], "stopped")

    def test_stop_adopts_verified_existing_pending_resource_without_replay_or_removal(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine) as docker:
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            identifier = next(iter(engine.items["network"]))
            docker.reset_mock()
            runner.stop(self.root, deployment.load(self.root), False)
            self.assertTrue(all(call.args[2] in ("ls", "inspect") for call in docker.call_args_list))
        durable = deployment.load(self.root)
        self.assertEqual(durable["network"], identifier)
        self.assertEqual(durable["creationIntents"]["network"]["state"], "recorded")
        self.assertEqual(durable["state"], "stopped")
        self.assertEqual(engine.counter, 1)
        self.assertFalse(engine.removals)
        self.assertIn(identifier, engine.items["network"])

    def test_inflight_name_conflict_preserves_ambiguity_until_repeated_cleanup(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            selector = "name=^" + re.escape(deployment.creation_name(self.record, "network")) + "$"
            engine.hidden_once.add(selector)
            with self.assertRaises(deployment.AmbiguousCreation):
                runner.stop(self.root, deployment.load(self.root), True)
            self.assertFalse(engine.removals)
            self.assertNotEqual(deployment.load(self.root)["state"], "stopped")
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(engine.counter, 1)
        self.assertEqual(len(engine.removals), 1)

    def test_preexisting_name_is_never_adopted_even_with_matching_owner(self):
        self.configure()
        engine = self.Engine(self)
        foreign = "f" * 64
        engine.items["network"][foreign] = {"Id": foreign,
            "Name": deployment.creation_name(self.record, "network"), "Labels": {deployment.LABEL: self.record["owner"]}}
        with patch.object(deployment, "docker", side_effect=engine):
            with self.assertRaises(deployment.Refused):
                self.create("network")
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertIn(foreign, engine.items["network"])
        self.assertFalse(engine.removals)
        self.assertNotIn("creationIntents", deployment.load(self.root))

    def test_failed_intent_persistence_prevents_create_request(self):
        self.configure()
        with patch.object(deployment, "docker", return_value=b"") as docker, \
                patch.object(deployment, "save", side_effect=OSError("synthetic durability failure")):
            with self.assertRaises(OSError):
                self.create("network")
        docker.assert_called_once()
        self.assertEqual(docker.call_args.args[1:3], ("network", "ls"))

    def test_lost_removal_response_and_reused_name_never_adopt_or_delete_replacement(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            self.create("volume")
            self.create("network")
            original = self.create("container")
            replacement = copy.deepcopy(engine.items["container"][original])
            replacement["Id"] = "f" * 64
            replacement["Config"]["Labels"][deployment.LABEL] = "unrelated-owner"
            engine.remove_loss.add(original)
            with self.assertRaises(deployment.Refused):
                runner.stop(self.root, self.record, True)
            engine.items["container"]["f" * 64] = replacement
            runner.stop(self.root, deployment.load(self.root), True)
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertIn("f" * 64, engine.items["container"])
        self.assertNotIn(("container", "f" * 64), engine.removals)
        self.assertEqual((self.root / "scylla/keep-data").read_bytes(), b"existing fixture data")

    def test_pending_container_conflicting_owner_mount_or_command_blocks_all_cleanup(self):
        self.configure()
        for conflict in ("owner", "mount", "volume", "command"):
            with self.subTest(conflict=conflict):
                self.record.update(network=None, container=None, runner=None, export=None, volume=None, creationIntents={})
                deployment.save(self.root, self.record)
                engine = self.Engine(self)
                with patch.object(deployment, "docker", side_effect=engine):
                    self.create("volume")
                    self.create("network")
                    engine.loss.add("container")
                    with self.assertRaises(deployment.AmbiguousCreation):
                        self.create("container")
                    item = next(iter(engine.items["container"].values()))
                    if conflict == "owner":
                        item["Config"]["Labels"][deployment.LABEL] = "unrelated-owner"
                    elif conflict == "mount":
                        item["Mounts"][0]["Destination"] = "/unread-unrelated-fixture"
                    elif conflict == "volume":
                        item["Mounts"][0]["Name"] = "unrelated-volume"
                    else:
                        item["Config"]["Cmd"] = ["different-command"]
                    with self.assertRaises(deployment.Refused):
                        runner.stop(self.root, deployment.load(self.root), True)
                self.assertFalse(engine.removals)
                self.assertIsNone(deployment.load(self.root)["container"])

    def test_datastore_volume_replacement_or_foreign_metadata_blocks_cleanup(self):
        for conflict in ("name", "driver", "owner-label", "intent-label"):
            with self.subTest(conflict=conflict):
                if not hasattr(self, "volume_configured"):
                    self.configure()
                    self.volume_configured = True
                self.record.update(network=None, container=None, runner=None, export=None, volume=None, creationIntents={})
                deployment.save(self.root, self.record)
                engine = self.Engine(self)
                with patch.object(deployment, "docker", side_effect=engine):
                    self.create("volume")
                    self.create("network")
                    identifier = self.create("container")
                    volume = self.record["volume"]
                    if conflict == "name":
                        engine.items["container"][identifier]["Mounts"][0]["Name"] = "f" * 64
                    elif conflict == "driver":
                        engine.items["volume"][volume]["Driver"] = "foreign"
                    elif conflict == "owner-label":
                        engine.items["volume"][volume]["Labels"][deployment.LABEL] = "foreign"
                    else:
                        engine.items["volume"][volume]["Labels"][deployment.INTENT_LABEL] = "f" * 32
                    with self.assertRaises(deployment.Refused):
                        runner.stop(self.root, deployment.load(self.root), True)
                self.assertFalse(engine.removals)
                self.assertIn(volume, engine.items["volume"])

    def test_lost_volume_response_recovers_only_the_labeled_volume_and_retains_it(self):
        self.configure()
        engine = self.Engine(self)
        engine.loss.add("volume")
        with patch.object(deployment, "docker", side_effect=engine):
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("volume")
            runner.stop(self.root, deployment.load(self.root), True)
        volume = deployment.load(self.root)["volume"]
        self.assertIn(volume, engine.items["volume"])
        self.assertFalse(engine.removals)

    def test_duplicate_network_results_are_removed_only_when_each_matches_same_intent(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            duplicate = copy.deepcopy(next(iter(engine.items["network"].values())))
            duplicate["Id"] = "f" * 64
            engine.items["network"]["f" * 64] = duplicate
            runner.stop(self.root, deployment.load(self.root), True)
            runner.stop(self.root, deployment.load(self.root), True)
        self.assertEqual(len(engine.removals), 2)
        self.assertFalse(engine.items["network"])

    def test_foreign_duplicate_network_blocks_recovery_without_deleting_any_candidate(self):
        self.configure()
        engine = self.Engine(self)
        with patch.object(deployment, "docker", side_effect=engine):
            engine.loss.add("network")
            with self.assertRaises(deployment.AmbiguousCreation):
                self.create("network")
            duplicate = copy.deepcopy(next(iter(engine.items["network"].values())))
            duplicate["Id"] = "f" * 64
            duplicate["Labels"][deployment.INTENT_LABEL] = "f" * 32
            engine.items["network"]["f" * 64] = duplicate
            with self.assertRaises(deployment.Refused):
                runner.stop(self.root, deployment.load(self.root), True)
        self.assertFalse(engine.removals)
        self.assertIsNone(deployment.load(self.root)["network"])

    def test_conflicting_nonce_configuration_or_membership_is_never_adopted_or_deleted(self):
        for conflict in ("nonce", "configuration", "membership"):
            with self.subTest(conflict=conflict):
                if not hasattr(self, "engine_configured"):
                    self.configure()
                    self.engine_configured = True
                self.record.update(network=None, container=None, runner=None, export=None, creationIntents={})
                deployment.save(self.root, self.record)
                engine = self.Engine(self)
                with patch.object(deployment, "docker", side_effect=engine):
                    engine.loss.add("network")
                    with self.assertRaises(deployment.AmbiguousCreation):
                        self.create("network")
                    item = next(iter(engine.items["network"].values()))
                    if conflict == "nonce":
                        item["Labels"][deployment.INTENT_LABEL] = "f" * 32
                    elif conflict == "configuration":
                        item["Internal"] = False
                    else:
                        item["Containers"]["f" * 64] = {}
                    with self.assertRaises(deployment.Refused):
                        runner.stop(self.root, deployment.load(self.root), True)
                self.assertFalse(engine.removals)
                self.assertIsNone(deployment.load(self.root)["network"])
                self.assertNotEqual(deployment.load(self.root)["state"], "stopped")


if __name__ == "__main__":
    unittest.main()
