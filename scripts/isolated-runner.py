#!/usr/bin/env python3
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

"""Docker-owned host lifecycle and Linux-only fixture runtime."""

import argparse
import base64
import copy
import contextlib
import datetime
import gzip
import hashlib
import hmac
import importlib.util
import io
import json
import os
import posixpath
from pathlib import Path
import re
import secrets
import select
import shlex
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import time
import uuid
import zipfile

sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("fixture_base", Path(__file__).with_name("isolated-deployment.py"))
base = importlib.util.module_from_spec(spec)
spec.loader.exec_module(base)

SOURCE_LABEL = "dev.gitstore.isolated-source-sha256"
ROLE_LABEL = "dev.gitstore.isolated-role"
TOOLS = ["scripts/isolated-deployment.py", "scripts/isolated-runner.py", "docker/isolated-runner.Dockerfile"]
INPUTS = ["gitstore-api", "gitstore-git-service", "shared", "schemas", "tests/integration",
          "go.work", "go.work.sum",
          "Cargo.toml", "Cargo.lock", "rust-toolchain.toml", ".cargo", "config/config.toml", *TOOLS]
IMAGE_ROOT = Path("/fixture/source")
IMAGE_ARTIFACTS = Path("/opt/fixture/artifacts")
CAPABILITIES_TEST_ARTIFACT = "capabilities-discovery"
CAPABILITIES_TEST_NAME = "TestCapabilitiesDiscoveryProtectedAndMetadataIntegration"
CAPABILITIES_TEST_TIMEOUT = 35 * 60
GO_MODULE_ROOTS = ("gitstore-api/go.mod", "tests/integration/go.mod")
GO_CACHE = ".isolated-go-cache"
CARGO_CACHE = ".isolated-cargo-vendor"
CARGO_REGISTRY = "registry+https://github.com/rust-lang/crates.io-index"
CARGO_INDEX = "index.crates.io-1949cf8c6b5b557f"
SOURCE_FILES_LIMIT = 32768
VENDOR_BYTES_LIMIT = 640 << 20
MANIFEST_BYTES_LIMIT = 16 << 20
BUILD_CONTEXT_BYTES_LIMIT = 1 << 30
# Reviewed public upstreams, not inferred from manifests, caches or hostnames.
# Additions require explicit review; never probe module visibility over the network.
PUBLIC_GO_MODULES = frozenset("""
cel.dev/expr
dario.cat/mergo
github.com/99designs/gqlgen
github.com/Azure/go-ansiterm
github.com/BurntSushi/toml
github.com/Microsoft/go-winio
github.com/adrg/frontmatter
github.com/agnivade/levenshtein
github.com/antlr4-go/antlr/v4
github.com/beorn7/perks
github.com/bytedance/gopkg
github.com/bytedance/sonic
github.com/bytedance/sonic/loader
github.com/cenkalti/backoff/v4
github.com/cenkalti/backoff/v5
github.com/cenkalti/backoff/v7
github.com/cespare/xxhash/v2
github.com/cloudwego/base64x
github.com/containerd/errdefs
github.com/containerd/errdefs/pkg
github.com/containerd/log
github.com/containerd/platforms
github.com/coreos/go-oidc/v3
github.com/cpuguy83/dockercfg
github.com/decred/dcrd/dcrec/secp256k1/v4
github.com/distribution/reference
github.com/docker/go-connections
github.com/docker/go-units
github.com/ebitengine/purego
github.com/felixge/httpsnoop
github.com/fsnotify/fsnotify
github.com/gabriel-vasile/mimetype
github.com/gin-contrib/cors
github.com/gin-contrib/sse
github.com/gin-gonic/gin
github.com/go-jose/go-jose/v4
github.com/go-logr/logr
github.com/go-logr/stdr
github.com/go-ole/go-ole
github.com/go-playground/locales
github.com/go-playground/universal-translator
github.com/go-playground/validator/v10
github.com/go-viper/mapstructure/v2
github.com/gobwas/glob
github.com/goccy/go-json
github.com/goccy/go-yaml
github.com/gocql/gocql
github.com/golang-jwt/jwt/v5
github.com/google/cel-go
github.com/google/uuid
github.com/gorilla/websocket
github.com/grpc-ecosystem/grpc-gateway/v2
github.com/hashicorp/go-immutable-radix
github.com/hashicorp/go-memdb
github.com/hashicorp/golang-lru
github.com/hashicorp/golang-lru/v2
github.com/joho/godotenv
github.com/json-iterator/go
github.com/klauspost/compress
github.com/klauspost/cpuid/v2
github.com/kylelemons/godebug
github.com/leodido/go-urn
github.com/lestrrat-go/blackmagic
github.com/lestrrat-go/dsig
github.com/lestrrat-go/dsig-secp256k1
github.com/lestrrat-go/httpcc
github.com/lestrrat-go/httprc/v3
github.com/lestrrat-go/jwx/v3
github.com/lestrrat-go/option/v2
github.com/lufia/plan9stats
github.com/magiconair/properties
github.com/mattn/go-isatty
github.com/moby/docker-image-spec
github.com/moby/go-archive
github.com/moby/moby/api
github.com/moby/moby/client
github.com/moby/patternmatcher
github.com/moby/sys/sequential
github.com/moby/sys/user
github.com/moby/sys/userns
github.com/moby/term
github.com/modern-go/concurrent
github.com/modern-go/reflect2
github.com/munnerz/goautoneg
github.com/open-policy-agent/opa
github.com/opencontainers/go-digest
github.com/opencontainers/image-spec
github.com/pelletier/go-toml/v2
github.com/power-devops/perfstat
github.com/prometheus/client_golang
github.com/prometheus/client_model
github.com/prometheus/common
github.com/prometheus/otlptranslator
github.com/prometheus/procfs
github.com/quic-go/qpack
github.com/quic-go/quic-go
github.com/sagikazarmark/locafero
github.com/santhosh-tekuri/jsonschema/v5
github.com/scylladb/go-reflectx
github.com/scylladb/gocql
github.com/scylladb/gocqlx/v3
github.com/segmentio/asm
github.com/shirou/gopsutil/v4
github.com/shopspring/decimal
github.com/sirupsen/logrus
github.com/sosodev/duration
github.com/spf13/afero
github.com/spf13/cast
github.com/spf13/pflag
github.com/spf13/viper
github.com/stretchr/testify
github.com/subosito/gotenv
github.com/testcontainers/testcontainers-go
github.com/tklauser/go-sysconf
github.com/tklauser/numcpus
github.com/twitchyliquid64/golang-asm
github.com/ugorji/go/codec
github.com/urfave/cli/v3
github.com/valyala/fastjson
github.com/vektah/gqlparser/v2
github.com/xeipuuv/gojsonpointer
github.com/xeipuuv/gojsonreference
github.com/yashtewari/glob-intersection
github.com/yusufpapurcu/wmi
go.mongodb.org/mongo-driver/v2
go.opentelemetry.io/auto/sdk
go.opentelemetry.io/contrib/bridges/otelzap
go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp
go.opentelemetry.io/otel
go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp
go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp
go.opentelemetry.io/otel/exporters/otlp/otlptrace
go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp
go.opentelemetry.io/otel/exporters/prometheus
go.opentelemetry.io/otel/log
go.opentelemetry.io/otel/metric
go.opentelemetry.io/otel/sdk
go.opentelemetry.io/otel/sdk/log
go.opentelemetry.io/otel/sdk/metric
go.opentelemetry.io/otel/trace
go.opentelemetry.io/proto/otlp
go.opentelemetry.io/proto/slim/otlp
go.uber.org/multierr
go.uber.org/zap
go.yaml.in/yaml/v3
golang.org/x/arch
golang.org/x/crypto
golang.org/x/exp
golang.org/x/mod
golang.org/x/net
golang.org/x/oauth2
golang.org/x/sync
golang.org/x/sys
golang.org/x/text
golang.org/x/time
golang.org/x/tools
google.golang.org/genproto/googleapis/api
google.golang.org/genproto/googleapis/rpc
google.golang.org/grpc
google.golang.org/protobuf
gopkg.in/inf.v0
gopkg.in/yaml.v2
gopkg.in/yaml.v3
""".split())


def open_directory(path):
    descriptor = os.open("/", os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in Path(os.path.abspath(path)).parts[1:]:
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=descriptor)
            os.close(descriptor)
            descriptor = child
        return descriptor
    except BaseException:
        os.close(descriptor)
        raise


def read_private(path):
    directory = open_directory(path.parent)
    try:
        descriptor = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
    finally:
        os.close(directory)
    with os.fdopen(descriptor, "rb") as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise base.Refused("unsafe private fixture file")
        limit = MANIFEST_BYTES_LIMIT if path.name in (".isolated-source.json", "manifest.json") else 1 << 20
        value = stream.read(limit + 1)
        if len(value) > limit:
            raise base.Refused("private fixture file exceeds bound")
        return value


def source_paths():
    if base.command(["git", "-C", str(base.REPO), "ls-files", "--others", "--exclude-standard",
                     "--", *INPUTS[:-len(TOOLS)]]).strip():
        raise base.Refused("untracked component inputs require explicit source inclusion")
    paths = base.command(["git", "-C", str(base.REPO), "ls-files", "-z", "--", *INPUTS]).decode().split("\0")
    return sorted(set(filter(None, paths)) | set(TOOLS))


def entry(root, relative):
    path = Path(relative)
    if path.is_absolute() or ".." in path.parts or not path.parts:
        raise base.Refused("source path escaped snapshot")
    directory = open_directory(root)
    try:
        for part in path.parts[:-1]:
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory)
            os.close(directory)
            directory = child
        name = path.name
        info = os.stat(name, dir_fd=directory, follow_symlinks=False)
        if stat.S_ISLNK(info.st_mode):
            value = os.readlink(name, dir_fd=directory)
            target = posixpath.normpath(posixpath.join(path.parent.as_posix(), value))
            if Path(value).is_absolute() or target == ".." or target.startswith("../"):
                raise base.Refused("source symlink escaped snapshot")
            mode, data = "120000", value.encode()
        elif stat.S_ISREG(info.st_mode):
            descriptor = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
            with os.fdopen(descriptor, "rb") as stream:
                opened = os.fstat(stream.fileno())
                if (not stat.S_ISREG(opened.st_mode)
                        or (opened.st_dev, opened.st_ino) != (info.st_dev, info.st_ino)):
                    raise base.Refused("source input replaced during capture")
                data = stream.read((64 << 20) + 1)
            if len(data) > 64 << 20:
                raise base.Refused("source input exceeds bound")
            mode = "100755" if opened.st_mode & 0o111 else "100644"
        else:
            raise base.Refused("unsupported source input")
    finally:
        os.close(directory)
    return {"path": relative, "mode": mode, "sha256": hashlib.sha256(data).hexdigest()}, data


def manifest_hash(entries):
    return hashlib.sha256(json.dumps(entries, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def go_manifest(source, relative):
    item, data = entry(source, relative)
    if item["mode"] != "100644":
        raise base.GoDependencyError("Go manifests must be regular non-executable files")
    requires, replaces, block = [], {}, None
    for line in data.decode().splitlines():
        tokens = shlex.split(line.split("//", 1)[0])
        if not tokens:
            continue
        if tokens == [")"]:
            block = None
            continue
        if len(tokens) == 2 and tokens[1] == "(":
            block = tokens[0]
            continue
        directive, values = (block, tokens) if block else (tokens[0], tokens[1:])
        if directive == "require":
            if len(values) != 2:
                raise base.GoDependencyError("unsupported required Go module syntax")
            requires.append(tuple(values))
        elif directive == "replace":
            if "=>" not in values:
                raise base.GoDependencyError("unsupported Go replacement syntax")
            index = values.index("=>")
            before, after = values[:index], values[index + 1:]
            if len(before) not in (1, 2) or len(after) not in (1, 2):
                raise base.GoDependencyError("unsupported Go replacement syntax")
            replaces[(before[0], before[1] if len(before) == 2 else None)] = after
        elif directive == "exclude":
            raise base.GoDependencyError("excluded Go modules require an explicit cache closure")
    return requires, replaces


def go_dependency_pins(source):
    pending, visited, modules, sums = list(GO_MODULE_ROOTS), set(), set(), {}
    while pending:
        relative = pending.pop()
        if relative in visited:
            continue
        visited.add(relative)
        if len(visited) > 32:
            raise base.GoDependencyError("local Go module closure exceeds bound")
        requires, replaces = go_manifest(source, relative)
        sum_path = str(Path(relative).with_name("go.sum"))
        try:
            item, data = entry(source, sum_path)
            if item["mode"] != "100644":
                raise base.GoDependencyError("Go checksums must be regular non-executable files")
        except FileNotFoundError:
            data = b""
        for line in data.decode().splitlines():
            fields = line.split()
            if len(fields) == 3:
                key, value = tuple(fields[:2]), fields[2]
                if key in sums and sums[key] != value:
                    raise base.GoDependencyError("conflicting repository Go checksums")
                sums[key] = value
        for module, version in requires:
            replacement = replaces.get((module, version), replaces.get((module, None)))
            if replacement and len(replacement) == 1:
                local = posixpath.normpath(posixpath.join(str(Path(relative).parent), replacement[0], "go.mod"))
                if (not replacement[0].startswith(".") or local.startswith("../")
                        or Path(local).is_absolute()):
                    raise base.GoDependencyError("local Go replacement escaped source snapshot")
                pending.append(local)
                continue
            if module not in PUBLIC_GO_MODULES:
                raise base.GoDependencyError("required Go module is not on the reviewed public allowlist")
            if replacement:
                module, version = replacement
            if (module not in PUBLIC_GO_MODULES
                    or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_./-]*", module)
                    or any(part in ("", ".", "..") for part in module.split("/"))
                    or not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.+-]*", version)):
                raise base.GoDependencyError("unsupported or non-public required Go dependency")
            modules.add((module, version))
    if len(modules) > 1024:
        raise base.GoDependencyError("required Go module closure exceeds bound")
    pins = []
    for module, version in sorted(modules):
        hashes = [sums.get((module, version)), sums.get((module, version + "/go.mod"))]
        if any(not value or not re.fullmatch(r"h1:[A-Za-z0-9+/]{43}=", value) for value in hashes):
            raise base.GoDependencyError("missing repository Go checksum: " + module + "@" + version)
        pins.append({"module": module, "version": version, "zipH1": hashes[0], "modH1": hashes[1]})
    return pins


def go_h1(files):
    digest = hashlib.sha256()
    for name, value in sorted(files):
        digest.update((hashlib.sha256(value).hexdigest() + "  " + name + "\n").encode())
    return "h1:" + base64.b64encode(digest.digest()).decode()


def go_zip_h1(data, module, version):
    digest = hashlib.sha256()
    with zipfile.ZipFile(io.BytesIO(data)) as bundle:
        members = bundle.infolist()
        if len(members) > 60000 or sum(member.file_size for member in members) > 512 << 20:
            raise base.GoDependencyError("required Go module archive exceeds bound")
        if any(member.orig_filename != member.filename for member in members):
            raise base.GoDependencyError("Go module ZIP member name changed during interpretation")
        if any(member.is_dir() for member in members):
            raise base.GoDependencyError("Go module ZIP directory entries are unsupported")
        files = members
        if len({member.filename for member in files}) != len(files):
            raise base.GoDependencyError("duplicate Go module archive member")
        for member in members:
            name = member.filename
            path = Path(name)
            kind = stat.S_IFMT(member.external_attr >> 16)
            if (not name.startswith(module + "@" + version + "/") or path.is_absolute()
                    or any(part in ("", ".", "..") for part in name.split("/"))
                    or "\\" in name or "\n" in name
                    or kind not in (0, stat.S_IFREG)):
                raise base.GoDependencyError("unsafe Go module archive member")
        for member in sorted(files, key=lambda value: value.filename):
            name = member.filename
            file_hash = hashlib.sha256()
            with bundle.open(member) as stream:
                while chunk := stream.read(65536):
                    file_hash.update(chunk)
            digest.update((file_hash.hexdigest() + "  " + name + "\n").encode())
    return "h1:" + base64.b64encode(digest.digest()).decode()


def seed_go_cache(source, cache):
    cache = Path(os.path.abspath(cache))
    descriptor = open_directory(cache)
    try:
        if os.fstat(descriptor).st_uid != os.getuid():
            raise base.GoDependencyError("Go cache input directory is not user-owned")
    finally:
        os.close(descriptor)
    pins = go_dependency_pins(source)
    files = []
    destination = source / GO_CACHE
    destination.mkdir(mode=0o700)
    total = 0
    for pin in pins:
        module, version = pin["module"], pin["version"]
        escaped = lambda value: "".join("!" + char.lower() if char.isupper() else char for char in value)
        prefix = escaped(module) + "/@v/" + escaped(version)
        captured = {}
        for suffix in (".zip", ".mod"):
            try:
                item, data = entry(cache, prefix + suffix)
            except FileNotFoundError:
                raise base.GoDependencyError("required cached Go module missing: " + module + "@" + version + suffix)
            if item["mode"] != "100644":
                raise base.GoDependencyError("unsafe cached Go module input: " + module + "@" + version)
            captured[suffix] = data
        try:
            zip_hash = go_zip_h1(captured[".zip"], module, version)
        except base.GoDependencyError:
            raise
        except (zipfile.BadZipFile, RuntimeError, ValueError, EOFError):
            raise base.GoDependencyError("invalid cached Go module archive: " + module + "@" + version)
        if zip_hash != pin["zipH1"] or go_h1([("go.mod", captured[".mod"])]) != pin["modH1"]:
            raise base.GoDependencyError("cached Go checksum mismatch: " + module + "@" + version)
        captured[".info"] = json.dumps({"Version": version}, sort_keys=True).encode()
        captured[".ziphash"] = (zip_hash + "\n").encode()
        for suffix, data in sorted(captured.items()):
            total += len(data)
            if total > 384 << 20:
                raise base.GoDependencyError("owned Go dependency cache exceeds bound")
            relative = GO_CACHE + "/download/" + prefix + suffix
            target = source / relative
            target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            base.private_write(target, data)
            files.append(entry(source, relative)[0])
    files.sort(key=lambda value: value["path"])
    document = {"schemaVersion": 1, "modules": pins, "files": files}
    data = json.dumps(document, sort_keys=True, separators=(",", ":")).encode()
    base.private_write(destination / "manifest.json", data)
    files.append(entry(source, GO_CACHE + "/manifest.json")[0])
    return files, hashlib.sha256(data).hexdigest()


def cargo_dependency_pins(source):
    item, data = entry(source, "gitstore-git-service/Cargo.lock")
    if item["mode"] != "100644":
        raise base.CargoDependencyError("Cargo lockfile must be a regular non-executable file")
    try:
        lock = base.tomllib.loads(data.decode())
    except (ValueError, UnicodeError):
        raise base.CargoDependencyError("invalid Cargo lockfile")
    packages = lock.get("package", [])
    if lock.get("version") != 4 or not isinstance(packages, list) or not 0 < len(packages) <= 2048:
        raise base.CargoDependencyError("unsupported or excessive Cargo lockfile")
    by_name = {}
    for package in packages:
        if not isinstance(package, dict):
            raise base.CargoDependencyError("invalid locked Cargo package")
        name, version = package.get("name", ""), package.get("version", "")
        if (not isinstance(name, str) or not isinstance(version, str)
                or not re.fullmatch(r"[A-Za-z0-9_-]+", name)
                or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.+-]*", version)):
            raise base.CargoDependencyError("unsafe locked crate name or version")
        registry = package.get("source")
        if registry is None:
            if name != "git-service":
                raise base.CargoDependencyError("unsupported local Cargo dependency")
        elif registry != CARGO_REGISTRY:
            raise base.CargoDependencyError("git/private/alternate Cargo registry dependencies are unsupported")
        elif (not isinstance(package.get("checksum"), str)
              or not re.fullmatch(r"[0-9a-f]{64}", package["checksum"])):
            raise base.CargoDependencyError("missing locked public crate checksum")
        by_name.setdefault(name, []).append(package)
    roots = by_name.get("git-service", [])
    if len(roots) != 1 or roots[0].get("source") is not None:
        raise base.CargoDependencyError("Cargo cache requires one locked Git service root")
    pending, visited, pins = roots[:], set(), []
    while pending:
        package = pending.pop()
        key = (package["name"], package["version"])
        if key in visited:
            continue
        visited.add(key)
        if package.get("source"):
            pins.append({"name": key[0], "version": key[1], "checksum": package["checksum"]})
        dependencies = package.get("dependencies", [])
        if not isinstance(dependencies, list) or any(not isinstance(value, str) for value in dependencies):
            raise base.CargoDependencyError("invalid locked Cargo dependencies")
        for dependency in dependencies:
            parts = dependency.split()
            candidates = by_name.get(parts[0], []) if parts else []
            if len(parts) > 1:
                candidates = [value for value in candidates if value["version"] == parts[1]]
            if len(candidates) != 1:
                raise base.CargoDependencyError("ambiguous or absent locked Cargo dependency")
            pending.extend(candidates)
    return sorted(pins, key=lambda value: (value["name"], value["version"]))


def cargo_index_path(name):
    name = name.lower()
    if len(name) < 3:
        return str(len(name)) + "/" + name
    if len(name) == 3:
        return "3/" + name[0] + "/" + name
    return name[:2] + "/" + name[2:4] + "/" + name


CARGO_NAME = r"[A-Za-z0-9_+.-]{1,128}"
CARGO_CRATE_NAME = r"[A-Za-z0-9_-]{1,64}"


def cargo_metadata_string(value, pattern, limit=256):
    if not isinstance(value, str) or len(value) > limit or not re.fullmatch(pattern, value):
        raise base.CargoDependencyError("unsupported or malformed Cargo metadata string")
    return value


def cargo_features(value, *, references=False):
    if not isinstance(value, list) or len(value) > 256:
        raise base.CargoDependencyError("invalid or excessive Cargo feature list")
    pattern = (rf"(?:dep:{CARGO_NAME}|{CARGO_NAME}(?:\??/{CARGO_NAME})?)"
               if references else CARGO_NAME)
    return [cargo_metadata_string(item, pattern) for item in value]


def cargo_feature_map(value):
    if not isinstance(value, dict) or len(value) > 2048:
        raise base.CargoDependencyError("invalid or excessive Cargo feature map")
    return {cargo_metadata_string(key, CARGO_NAME): cargo_features(items, references=True)
            for key, items in value.items()}


def cargo_target(value):
    value = cargo_metadata_string(value, r"[A-Za-z0-9_.,=()\" -]+", 1024)
    if not value.startswith("cfg("):
        return cargo_metadata_string(value, r"[A-Za-z0-9_]+(?:-[A-Za-z0-9_]+){2,4}", 128)
    tokens = re.findall(r'[A-Za-z_][A-Za-z0-9_]*|"[A-Za-z0-9_.-]*"|[(),=]', value)
    if "".join(tokens) != re.sub(r"\s+", "", value) or len(tokens) > 256:
        raise base.CargoDependencyError("invalid Cargo target expression")
    position = 2
    def expression(depth=0):
        nonlocal position
        if depth > 16 or position >= len(tokens) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", tokens[position]):
            raise base.CargoDependencyError("invalid Cargo target predicate")
        name = tokens[position]
        position += 1
        if position < len(tokens) and tokens[position] == "(":
            if name not in ("all", "any", "not"):
                raise base.CargoDependencyError("unsupported Cargo target predicate")
            position += 1
            count = 0
            while position < len(tokens) and tokens[position] != ")":
                expression(depth + 1)
                count += 1
                if position < len(tokens) and tokens[position] == ",":
                    position += 1
                elif position >= len(tokens) or tokens[position] != ")":
                    raise base.CargoDependencyError("invalid Cargo target arguments")
            if position >= len(tokens) or name == "not" and count != 1:
                raise base.CargoDependencyError("invalid Cargo target arguments")
            position += 1
        elif position < len(tokens) and tokens[position] == "=":
            position += 1
            if position >= len(tokens) or not tokens[position].startswith('"'):
                raise base.CargoDependencyError("invalid Cargo target value")
            position += 1
    expression()
    if tokens[:2] != ["cfg", "("] or tokens[position:] != [")"]:
        raise base.CargoDependencyError("invalid Cargo target framing")
    return value


def cargo_record(value, pin):
    required = {"name", "vers", "cksum", "deps", "features", "yanked"}
    optional = {"links", "rust_version", "features2", "v", "pubtime"}
    if (not isinstance(value, dict) or not required <= value.keys()
            or value.keys() - required - optional
            or any(value[key] != pin[expected] for key, expected in
                   (("name", "name"), ("vers", "version"), ("cksum", "checksum")))):
        raise base.CargoDependencyError("unexpected Cargo metadata or locked record/checksum mismatch")
    if type(value["yanked"]) is not bool or not isinstance(value["deps"], list) or len(value["deps"]) > 512:
        raise base.CargoDependencyError("invalid Cargo yanked flag or dependencies")
    record = {"name": pin["name"], "vers": pin["version"], "cksum": pin["checksum"],
              "yanked": value["yanked"], "features": cargo_feature_map(value["features"]), "deps": []}
    for key, pattern in (("links", CARGO_NAME), ("rust_version", r"[0-9]{1,3}\.[0-9]{1,3}(?:\.[0-9]{1,3})?")):
        if value.get(key) is not None:
            record[key] = cargo_metadata_string(value[key], pattern, 128)
    if "v" in value:
        if type(value["v"]) is not int or value["v"] not in (1, 2):
            raise base.CargoDependencyError("unsupported Cargo index schema version")
        record["v"] = value["v"]
    if "features2" in value:
        if value.get("v") != 2:
            raise base.CargoDependencyError("Cargo features2 requires schema version 2")
        record["features2"] = cargo_feature_map(value["features2"])
    if "pubtime" in value:
        cargo_metadata_string(value["pubtime"], r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}(?:\.[0-9]{1,9})?Z", 40)
        try:
            datetime.datetime.fromisoformat(value["pubtime"])
        except ValueError:
            raise base.CargoDependencyError("invalid Cargo publication time")
    required_dependency = {"name", "req", "features", "optional", "default_features"}
    optional_dependency = {"target", "kind", "registry", "package", "public"}
    comparator = r"(?:>=|<=|>|<|=|~|\^)?\s*(?:[0-9]{1,10}|[xX*])(?:\.(?:[0-9]{1,10}|[xX*])){0,2}(?:-[A-Za-z0-9.-]+)?(?:\+[A-Za-z0-9.-]+)?"
    for dependency in value["deps"]:
        if (not isinstance(dependency, dict) or not required_dependency <= dependency.keys()
                or dependency.keys() - required_dependency - optional_dependency):
            raise base.CargoDependencyError("unexpected Cargo dependency metadata")
        item = {"name": cargo_metadata_string(dependency["name"], CARGO_CRATE_NAME),
                "features": cargo_features(dependency["features"])}
        requirement = cargo_metadata_string(dependency["req"], r"[A-Za-z0-9.*<>=~^,+ -]{1,256}")
        if any(not re.fullmatch(comparator, part.strip()) for part in requirement.split(",")):
            raise base.CargoDependencyError("unsupported Cargo version requirement")
        item["req"] = requirement
        for key in ("optional", "default_features", "public"):
            if key in dependency:
                if type(dependency[key]) is not bool:
                    raise base.CargoDependencyError("invalid Cargo dependency boolean")
                item[key] = dependency[key]
        if dependency.get("kind") not in (None, "normal", "dev", "build"):
            raise base.CargoDependencyError("invalid Cargo dependency kind")
        item["kind"] = dependency.get("kind") or "normal"
        if dependency.get("registry") not in (None, CARGO_REGISTRY.removeprefix("registry+"),
                                             "sparse+https://index.crates.io/"):
            raise base.CargoDependencyError("private/alternate Cargo index dependency is unsupported")
        if dependency.get("package") is not None:
            item["package"] = cargo_metadata_string(dependency["package"], CARGO_CRATE_NAME)
        if dependency.get("target") is not None:
            item["target"] = cargo_target(dependency["target"])
        record["deps"].append(item)
    dependencies = {item["name"] for item in record["deps"]}
    optional_dependencies = {item["name"] for item in record["deps"] if item["optional"]}
    features = {**record["features"], **record.get("features2", {})}
    for items in features.values():
        for feature in items:
            if feature.startswith("dep:"):
                if feature[4:] not in optional_dependencies:
                    raise base.CargoDependencyError("invalid explicit Cargo dependency feature")
            elif "/" in feature:
                dependency = feature.split("/")[0].removesuffix("?")
                if dependency not in dependencies or "?" in feature and dependency not in optional_dependencies:
                    raise base.CargoDependencyError("invalid Cargo dependency feature reference")
            elif feature not in features and feature not in optional_dependencies:
                raise base.CargoDependencyError("unknown Cargo feature reference")
    return record


def cargo_json_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise base.CargoDependencyError("duplicate Cargo metadata field")
        result[key] = value
    return result


def cargo_index_records(data, pins):
    if not data.startswith(b"\x03\x02\x00\x00\x00"):
        raise base.CargoDependencyError("unsupported public Cargo sparse index cache format")
    parts = data[5:].split(b"\0")[1:]
    if not parts or parts[-1] != b"" or len(parts[:-1]) % 2:
        raise base.CargoDependencyError("invalid Cargo sparse index record framing")
    wanted = {pin["version"]: pin for pin in pins}
    records = {}
    for offset in range(0, len(parts) - 1, 2):
        try:
            version = parts[offset].decode()
        except UnicodeError:
            raise base.CargoDependencyError("invalid Cargo index version encoding")
        if version not in wanted:
            continue
        if len(parts[offset + 1]) > 1 << 20:
            raise base.CargoDependencyError("locked Cargo index record exceeds bound")
        try:
            value = json.loads(parts[offset + 1], object_pairs_hook=cargo_json_object)
        except (ValueError, UnicodeError, RecursionError):
            raise base.CargoDependencyError("invalid locked Cargo index JSON")
        pin = wanted[version]
        if version in records:
            raise base.CargoDependencyError("duplicate locked Cargo index record")
        records[version] = cargo_record(value, pin)
    if set(records) != set(wanted):
        raise base.CargoDependencyError("required locked Cargo index record is missing")
    # This resolver-only projection is temporary; the index is never transferred.
    output = b'\x03\x02\x00\x00\x00etag: "gitstore-isolated"\0'
    for version in sorted(records):
        output += version.encode() + b"\0" + json.dumps(records[version], sort_keys=True,
                                                       separators=(",", ":")).encode() + b"\0"
    return output


def verify_crate_archive(data, pin):
    label = pin["name"] + "-" + pin["version"]
    if hashlib.sha256(data).hexdigest() != pin["checksum"]:
        raise base.CargoDependencyError("cached crate checksum mismatch: " + label)
    try:
        with gzip.GzipFile(fileobj=io.BytesIO(data)) as stream:
            unpacked = stream.read((512 << 20) + 1)
        if len(unpacked) > 512 << 20:
            raise base.CargoDependencyError("crate archive exceeds decompressed bound")
        names, total = set(), 0
        with tarfile.open(fileobj=io.BytesIO(unpacked), mode="r:") as bundle:
            for member in bundle:
                name = member.name.rstrip("/") if member.isdir() else member.name
                if (name in names or ("\0" in name or "\\" in name or "\n" in name)
                        or Path(name).is_absolute() or any(part in ("", ".", "..") for part in name.split("/"))
                        or not (name.startswith(label + "/") or member.isdir() and name == label)
                        or not (member.isfile() or member.isdir()) or member.sparse is not None
                        or member.mode & 0o6000):
                    raise base.CargoDependencyError("unsafe crate archive member: " + label)
                names.add(name)
                total += member.size
                if len(names) > 60000 or total > 512 << 20:
                    raise base.CargoDependencyError("crate archive membership exceeds bound")
    except base.CargoDependencyError:
        raise
    except (tarfile.TarError, OSError, EOFError, ValueError):
        raise base.CargoDependencyError("invalid cached crate archive: " + label)


def installed_rust_toolchain(channel):
    rustup_home = Path(os.environ.get("RUSTUP_HOME", Path.home() / ".rustup"))
    try:
        root = open_directory(rustup_home)
    except PermissionError:
        raise PermissionError("Rustup home inspection permission denied")
    except OSError:
        raise base.CargoDependencyError("verified Rustup home is unavailable")
    try:
        if os.fstat(root).st_uid != os.getuid():
            raise base.CargoDependencyError("Rustup home is not user-owned")
    finally:
        os.close(root)
    toolchains = rustup_home / "toolchains"
    try:
        directory = open_directory(toolchains)
    except PermissionError:
        raise PermissionError("installed Rust toolchain inspection permission denied")
    except OSError:
        raise base.CargoDependencyError("installed pinned Rust toolchain is unavailable")
    candidates = []
    try:
        with os.scandir(directory) as children:
            for child in children:
                if child.name != channel and not child.name.startswith(channel + "-"):
                    continue
                if not re.fullmatch(re.escape(channel) + r"(?:-[A-Za-z0-9_]+)+", child.name):
                    raise base.CargoDependencyError("unsafe installed Rust toolchain name")
                info = os.stat(child.name, dir_fd=directory, follow_symlinks=False)
                if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
                    raise base.CargoDependencyError("unsafe installed Rust toolchain directory")
                bindir = toolchains / child.name / "bin"
                try:
                    binfd = open_directory(bindir)
                    try:
                        tools = []
                        for name in ("cargo", "rustc"):
                            executable = os.stat(name, dir_fd=binfd, follow_symlinks=False)
                            if (not stat.S_ISREG(executable.st_mode) or executable.st_uid != os.getuid()
                                    or not executable.st_mode & 0o111):
                                raise base.CargoDependencyError("unsafe installed Rust toolchain executable")
                            tools.append(bindir / name)
                    finally:
                        os.close(binfd)
                except FileNotFoundError:
                    continue
                candidates.append((child.name, *tools))
    except PermissionError:
        raise PermissionError("installed Rust toolchain inspection permission denied")
    finally:
        os.close(directory)
    override = os.environ.get("ISOLATED_DEPLOYMENT_CARGO")
    if override:
        candidate = Path(os.path.abspath(override))
        matches = [item for item in candidates if item[1] == candidate]
        if len(matches) != 1:
            raise base.CargoDependencyError("requested Cargo is not in the verified pinned Rust toolchain")
        return matches[0][1], matches[0][2]
    if len(candidates) != 1:
        raise base.CargoDependencyError("expected one installed pinned Rust toolchain")
    return candidates[0][1], candidates[0][2]


def verify_tool_version(executable, tool, channel, environment):
    try:
        result = subprocess.run([str(executable), "--version"], env=environment,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15)
    except PermissionError:
        raise PermissionError("pinned " + tool + " execution permission denied")
    except subprocess.TimeoutExpired:
        raise base.CargoDependencyError("pinned " + tool + " version check timed out")
    except OSError:
        raise base.CargoDependencyError("pinned " + tool + " executable could not be started")
    if result.returncode:
        if base.permission_denied(result.stderr) or base.permission_denied(result.stdout):
            raise PermissionError("pinned " + tool + " execution permission denied")
        raise base.CargoDependencyError("pinned " + tool + " version command failed")
    if not re.match(re.escape(tool.encode()) + rb" " + re.escape(channel.encode()) + rb"(?:\s|$)",
                    result.stdout.strip()):
        raise base.CargoDependencyError(tool + " does not match the pinned Rust toolchain")


def normalize_cargo_vendor_file(source, relative):
    path = Path(relative)
    if (path.is_absolute() or ".." in path.parts
            or path.parts[:2] != (CARGO_CACHE, "vendor")):
        raise base.CargoDependencyError("Cargo normalization escaped the owned vendor tree")
    directory = open_directory(source)
    try:
        for part in path.parts[:-1]:
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory)
            os.close(directory)
            directory = child
        before = os.stat(path.name, dir_fd=directory, follow_symlinks=False)
        if (not stat.S_ISREG(before.st_mode) or before.st_mode & 0o6000
                or before.st_uid != os.getuid() or before.st_nlink != 1):
            raise base.CargoDependencyError("unsafe Cargo vendor file")
        descriptor = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
        try:
            opened = os.fstat(descriptor)
            if (not stat.S_ISREG(opened.st_mode) or opened.st_mode & 0o6000
                    or opened.st_uid != os.getuid() or opened.st_nlink != 1
                    or (opened.st_dev, opened.st_ino) != (before.st_dev, before.st_ino)):
                raise base.CargoDependencyError("Cargo vendor file replaced during normalization")
            mode = 0o755 if opened.st_mode & 0o111 else 0o644
            os.fchmod(descriptor, mode)
        finally:
            os.close(descriptor)
    finally:
        os.close(directory)


def seed_cargo_cache(source, cache):
    cache = Path(os.path.abspath(cache))
    descriptor = open_directory(cache)
    try:
        if os.fstat(descriptor).st_uid != os.getuid():
            raise base.CargoDependencyError("Cargo registry cache input is not user-owned")
    finally:
        os.close(descriptor)
    pins = cargo_dependency_pins(source)
    destination = source / CARGO_CACHE
    destination.mkdir(mode=0o700)
    archives, missing, total = {}, [], 0
    for pin in pins:
        relative = "cache/" + CARGO_INDEX + "/" + pin["name"] + "-" + pin["version"] + ".crate"
        try:
            item, data = entry(cache, relative)
        except FileNotFoundError:
            missing.append(pin)
            continue
        if item["mode"] != "100644":
            raise base.CargoDependencyError("unsafe cached public crate input")
        verify_crate_archive(data, pin)
        total += len(data)
        if total > 256 << 20:
            raise base.CargoDependencyError("locked Cargo archives exceed preparation bound")
        archives[(pin["name"], pin["version"])] = data
    if missing:
        identifiers = ", ".join(pin["name"] + "@" + pin["version"] for pin in missing)
        raise base.CargoDependencyError("required locked Cargo archives missing: " + identifiers
                                        + "; no download attempted")

    channel = base.tomllib.loads((source / "rust-toolchain.toml").read_text())["toolchain"]["channel"]
    if not re.fullmatch(r"[A-Za-z0-9.-]+", channel):
        raise base.CargoDependencyError("invalid pinned Rust toolchain for offline vendoring")
    cargo, rustc = installed_rust_toolchain(channel)

    stage = source / ".isolated-cargo-vendor-stage"
    stage.mkdir(mode=0o700)
    home = stage / "cargo-home"
    index_root = home / "registry" / "index" / CARGO_INDEX
    archive_root = home / "registry" / "cache" / CARGO_INDEX
    for path in (index_root / ".cache", archive_root):
        path.mkdir(mode=0o700, parents=True)
    grouped = {}
    for pin in pins:
        grouped.setdefault(pin["name"], []).append(pin)
    for name, versions in sorted(grouped.items()):
        relative = "index/" + CARGO_INDEX + "/.cache/" + cargo_index_path(name)
        try:
            _, data = entry(cache, relative)
        except FileNotFoundError:
            raise base.CargoDependencyError("required public Cargo index cache is missing: " + name)
        target = index_root / ".cache" / cargo_index_path(name)
        target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        base.private_write(target, cargo_index_records(data, versions))
    base.private_write(index_root / "config.json",
                       b'{"dl":"https://static.crates.io/crates","api":"https://crates.io"}')
    for pin in pins:
        target = archive_root / (pin["name"] + "-" + pin["version"] + ".crate")
        base.private_write(target, archives[(pin["name"], pin["version"])])
    vendor = destination / "vendor"
    command = [cargo, "vendor", "--manifest-path", str(source / "gitstore-git-service" / "Cargo.toml"),
               "--locked", "--offline", str(vendor)]
    environment = {"PATH": str(Path(cargo).parent) + os.pathsep + os.defpath,
                   "HOME": str(stage / "home"), "TMPDIR": str(stage),
                   "CARGO_HOME": str(home), "CARGO_NET_OFFLINE": "true",
                   "CARGO_REGISTRIES_CRATES_IO_PROTOCOL": "sparse",
                   "RUSTUP_AUTO_INSTALL": "0"}
    try:
        verify_tool_version(cargo, "cargo", channel, environment)
        verify_tool_version(rustc, "rustc", channel, environment)
        result = subprocess.run(command, cwd=source / "gitstore-git-service", env=environment,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=600, umask=0o022)
        if result.returncode:
            if base.permission_denied(result.stderr) or base.permission_denied(result.stdout):
                raise PermissionError("offline Cargo vendoring permission denied")
            raise base.CargoDependencyError("offline Cargo vendoring failed; no network or download attempted")
    except PermissionError:
        raise
    except subprocess.TimeoutExpired:
        raise base.CargoDependencyError("offline Cargo vendoring timed out; no network or download attempted")
    except OSError:
        raise base.CargoDependencyError("pinned Cargo executable could not be started")
    finally:
        shutil.rmtree(stage)

    cargo_config = destination / "config.toml"
    base.private_write(cargo_config, b'[source.crates-io]\nreplace-with = "vendored-sources"\n'
                       b'[source.vendored-sources]\ndirectory = "cargo-home/vendor"\n')
    expected_packages = {(pin["name"], pin["version"]) for pin in pins}
    observed_packages = set()
    with os.scandir(vendor) as children:
        for child in children:
            if not child.is_dir(follow_symlinks=False) or child.is_symlink():
                raise base.CargoDependencyError("unexpected Cargo vendor root entry")
            _, manifest_data = entry(source, CARGO_CACHE + "/vendor/" + child.name + "/Cargo.toml")
            try:
                package = base.tomllib.loads(manifest_data.decode()).get("package", {})
            except (ValueError, UnicodeError):
                raise base.CargoDependencyError("invalid Cargo vendored package manifest")
            identity = (package.get("name"), package.get("version"))
            if identity not in expected_packages or identity in observed_packages:
                raise base.CargoDependencyError("Cargo vendor output does not match the locked package closure")
            observed_packages.add(identity)
    if observed_packages != expected_packages:
        raise base.CargoDependencyError("Cargo vendor output is missing locked packages")
    files = []
    pending = [(vendor, "vendor")]
    total = 0
    while pending:
        directory, prefix = pending.pop()
        with os.scandir(directory) as children:
            for child in children:
                relative = posixpath.join(prefix, child.name)
                if child.is_dir(follow_symlinks=False):
                    if child.is_symlink():
                        raise base.CargoDependencyError("unsafe Cargo vendor directory")
                    pending.append((Path(child.path), relative))
                else:
                    normalize_cargo_vendor_file(source, CARGO_CACHE + "/" + relative)
                    item, data = entry(source, CARGO_CACHE + "/" + relative)
                    if item["mode"] not in ("100644", "100755"):
                        raise base.CargoDependencyError("unsafe Cargo vendor file")
                    total += len(data)
                    if total > VENDOR_BYTES_LIMIT or len(files) >= SOURCE_FILES_LIMIT:
                        raise base.CargoDependencyError("Cargo vendor membership exceeds bound")
                    files.append(item)
    files.append(entry(source, CARGO_CACHE + "/config.toml")[0])
    files.sort(key=lambda value: value["path"])
    document = {"schemaVersion": 2, "registry": CARGO_REGISTRY, "packages": pins,
                "files": files}
    data = json.dumps(document, sort_keys=True, separators=(",", ":")).encode()
    if len(data) > MANIFEST_BYTES_LIMIT:
        raise base.CargoDependencyError("Cargo vendor manifest exceeds bound")
    base.private_write(destination / "manifest.json", data)
    files.append(entry(source, CARGO_CACHE + "/manifest.json")[0])
    return files, hashlib.sha256(data).hexdigest()


def repository_manifest(manifest):
    files = [item for item in manifest["files"]
             if not item["path"].startswith((GO_CACHE + "/", CARGO_CACHE + "/"))]
    return {**manifest, "files": files, "sourceSHA256": manifest_hash(files)}


def verify_go_cache(source, manifest):
    expected = manifest.get("goDependenciesSHA256")
    cache_files = [item for item in manifest["files"] if item["path"].startswith(GO_CACHE + "/")]
    if not expected:
        if cache_files:
            raise base.GoDependencyError("unattested Go cache input")
        return
    _, data = entry(source, GO_CACHE + "/manifest.json")
    if hashlib.sha256(data).hexdigest() != expected:
        raise base.GoDependencyError("Go dependency cache manifest changed")
    document = json.loads(data)
    if (document.get("schemaVersion") != 1 or document["modules"] != go_dependency_pins(source)
            or document["files"] != [item for item in cache_files if item["path"] != GO_CACHE + "/manifest.json"]):
        raise base.GoDependencyError("Go dependency cache membership or pins changed")


def verify_cargo_cache(source, manifest):
    expected = manifest.get("cargoDependenciesSHA256")
    files = [item for item in manifest["files"] if item["path"].startswith(CARGO_CACHE + "/")]
    if not expected:
        if files:
            raise base.CargoDependencyError("unattested Cargo cache input")
        return
    _, data = entry(source, CARGO_CACHE + "/manifest.json")
    if hashlib.sha256(data).hexdigest() != expected:
        raise base.CargoDependencyError("Cargo cache manifest changed")
    document = json.loads(data)
    pins = cargo_dependency_pins(source)
    if (document.get("schemaVersion") != 2 or document.get("registry") != CARGO_REGISTRY
            or document["packages"] != pins
            or document["files"] != [item for item in files if item["path"] != CARGO_CACHE + "/manifest.json"]):
        raise base.CargoDependencyError("Cargo cache membership or locked pins changed")
    for item in document["files"]:
        if item["path"].startswith(CARGO_CACHE + "/vendor/"):
            info = (source / item["path"]).stat(follow_symlinks=False)
            expected_mode = 0o755 if item["mode"] == "100755" else 0o644
            if not stat.S_ISREG(info.st_mode) or stat.S_IMODE(info.st_mode) != expected_mode:
                raise base.CargoDependencyError("unsafe or changed Cargo vendor file mode")


def tree_members(root, allowed_directories, runtime_storage=False):
    files, directories = set(), set()
    pending = [(open_directory(root), "")]
    try:
        while pending:
            directory, prefix = pending.pop()
            try:
                with os.scandir(directory) as children:
                    for child in children:
                        relative = posixpath.join(prefix, child.name)
                        if runtime_storage and relative == ".gitstore" and child.is_dir(follow_symlinks=False):
                            continue
                        if child.is_dir(follow_symlinks=False):
                            if relative not in allowed_directories or len(pending) >= 1024:
                                raise base.Refused("unexpected source directory or excessive breadth")
                            directories.add(relative)
                            pending.append((os.open(child.name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW,
                                                    dir_fd=directory), relative))
                        else:
                            files.add(relative)
                        if len(files) + len(directories) > 60000:
                            raise base.Refused("source tree exceeds membership bound")
            finally:
                os.close(directory)
    finally:
        for directory, _ in pending:
            os.close(directory)
    return files, directories


def verify_source(root, manifest, *, exact=True, runtime_storage=False):
    paths = [item["path"] for item in manifest["files"]]
    if not 0 < len(paths) <= SOURCE_FILES_LIMIT or paths != sorted(set(paths)):
        raise base.Refused("invalid source manifest topology")
    actual = [entry(root, path)[0] for path in paths]
    if actual != manifest["files"] or manifest_hash(actual) != manifest["sourceSHA256"]:
        raise base.Refused("source bytes differ from sealed snapshot")
    if exact:
        allowed_directories = {parent.as_posix() for path in paths for parent in Path(path).parents
                               if parent != Path(".")}
        files, directories = tree_members(root, allowed_directories, runtime_storage)
        if files != set(paths) | {".isolated-source.json"} or directories != allowed_directories:
            raise base.Refused("source tree membership differs from sealed snapshot")
        verify_go_cache(root, manifest)
        verify_cargo_cache(root, manifest)


def prepare(root, *, daemon=None, go_cache=None, cargo_cache=None):
    if daemon is not None:
        daemon = base.daemon_configuration(daemon["host"], daemon["id"])
    root = base.checked_root(root)
    root.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    root.mkdir(mode=0o700)
    info = root.stat()
    owner = uuid.uuid4().hex
    record = {"schemaVersion": base.VERSION, "owner": owner, "root": str(root),
              "device": info.st_dev, "inode": info.st_ino, "uid": os.getuid(),
              "name": "gitstore-isolated-" + owner, "mode": "linux-runner", "state": "prepared",
              "processes": [], "container": None, "runner": None, "network": None, "export": None, "volume": None}
    if daemon is not None:
        record["daemon"] = daemon
    base.private_write(root / "owner", owner)
    base.private_write(root / "lock", "")
    base.save(root, record)
    for name in ("docker", "home", "scratch", "runtime", "image-context"):
        (root / name).mkdir(mode=0o700)
    destination = root / "image-context/source"
    destination.mkdir(mode=0o700)
    files = []
    for relative in source_paths():
        if relative.startswith((GO_CACHE + "/", CARGO_CACHE + "/")):
            raise base.Refused("repository source collides with reserved dependency cache namespace")
        item, data = entry(base.REPO, relative)
        files.append(item)
        target = destination / relative
        target.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
        if item["mode"] == "120000":
            target.symlink_to(data.decode())
        else:
            with target.open("xb") as stream:
                stream.write(data)
            target.chmod(0o755 if item["mode"] == "100755" else 0o644)
    dependency_digest = None
    if go_cache:
        dependencies, dependency_digest = seed_go_cache(destination, go_cache)
        files.extend(dependencies)
    cargo_digest = None
    if cargo_cache:
        dependencies, cargo_digest = seed_cargo_cache(destination, cargo_cache)
        files.extend(dependencies)
    files.sort(key=lambda value: value["path"])
    manifest = {"schemaVersion": 1, "workingTreeSnapshot": True,
                "sourceRevision": base.command(["git", "-C", str(base.REPO), "rev-parse", "HEAD"]).decode().strip(),
                "sourceSHA256": manifest_hash(files), "files": files}
    if dependency_digest:
        manifest["goDependenciesSHA256"] = dependency_digest
        record["goDependenciesSHA256"] = dependency_digest
    if cargo_digest:
        manifest["cargoDependenciesSHA256"] = cargo_digest
        record["cargoDependenciesSHA256"] = cargo_digest
    verify_source(base.REPO, repository_manifest(manifest), exact=False)
    manifest_data = json.dumps(manifest)
    if len(manifest_data.encode()) > MANIFEST_BYTES_LIMIT:
        raise base.Refused("source manifest exceeds bound")
    base.private_write(destination / ".isolated-source.json", manifest_data)
    verify_source(destination, manifest)
    record["sourceSHA256"] = manifest["sourceSHA256"]
    base.save(root, record)
    if daemon is not None:
        base.pin_daemon(root, record)
    return record


def snapshot(root, record):
    source = root / "image-context/source"
    manifest = json.loads(read_private(source / ".isolated-source.json"))
    if (manifest["sourceSHA256"] != record["sourceSHA256"]
            or manifest.get("goDependenciesSHA256") != record.get("goDependenciesSHA256")
            or manifest.get("cargoDependenciesSHA256") != record.get("cargoDependenciesSHA256")):
        raise base.Refused("snapshot identity changed")
    verify_source(source, manifest)
    repository = repository_manifest(manifest)
    verify_source(base.REPO, repository, exact=False)
    if source_paths() != [item["path"] for item in repository["files"]]:
        raise base.Refused("source input set changed")
    return source, manifest


class BoundedBuildWriter:
    def __init__(self, output):
        self.output = output

    def tell(self):
        return self.output.tell()

    def write(self, data):
        if self.tell() + len(data) > BUILD_CONTEXT_BYTES_LIMIT:
            raise base.Refused("build context exceeds bound")
        return self.output.write(data)


def write_build_archive(source, manifest, output):
    verify_source(source, manifest)
    with tarfile.open(fileobj=BoundedBuildWriter(output), mode="w") as bundle:
        for expected in manifest["files"]:
            actual, data = entry(source, expected["path"])
            if actual != expected:
                raise base.Refused("source changed while capturing build input")
            member = tarfile.TarInfo("source/" + expected["path"])
            member.mode = 0o755 if expected["mode"] == "100755" else 0o644
            if expected["mode"] == "120000":
                member.type = tarfile.SYMTYPE
                member.linkname = data.decode()
                bundle.addfile(member)
            else:
                member.size = len(data)
                bundle.addfile(member, io.BytesIO(data))
        data = json.dumps(manifest).encode()
        if len(data) > MANIFEST_BYTES_LIMIT:
            raise base.Refused("source manifest exceeds bound")
        member = tarfile.TarInfo("source/.isolated-source.json")
        member.mode, member.size = 0o644, len(data)
        bundle.addfile(member, io.BytesIO(data))
    verify_source(source, manifest)


def build_archive(source, manifest):
    output = io.BytesIO()
    write_build_archive(source, manifest, output)
    return output.getvalue()


def unlink_owned_build_input(directory, filename, descriptor):
    try:
        owned = os.fstat(descriptor)
        named = os.stat(filename, dir_fd=directory, follow_symlinks=False)
        if (not stat.S_ISREG(owned.st_mode) or owned.st_uid != os.getuid() or owned.st_nlink != 1
                or not stat.S_ISREG(named.st_mode) or named.st_uid != os.getuid()
                or (owned.st_dev, owned.st_ino) != (named.st_dev, named.st_ino)):
            raise base.Refused("build input cleanup identity changed; retain the fixture")
        os.unlink(filename, dir_fd=directory)
    except PermissionError:
        raise PermissionError("owned build input cleanup permission denied; retain the fixture")
    except OSError:
        raise base.Refused("owned build input cleanup failed; retain the fixture")


@contextlib.contextmanager
def sealed_build_input(root, source, manifest):
    root = base.checked_root(root)
    base.load(root)
    directory = open_directory(root)
    filename = "build-input-" + uuid.uuid4().hex + ".tar"
    descriptor = None
    reader = None
    unlink_attempted = False
    try:
        descriptor = os.open(filename, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW,
                             0o600, dir_fd=directory)
        with os.fdopen(descriptor, "w+b", closefd=False) as output:
            write_build_archive(source, manifest, output)
            output.flush()
            os.fsync(descriptor)
        sealed = os.fstat(descriptor)
        os.fchmod(descriptor, 0o400)
        reader = os.open(filename, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=directory)
        opened = os.fstat(reader)
        named = os.stat(filename, dir_fd=directory, follow_symlinks=False)
        if (not stat.S_ISREG(opened.st_mode) or opened.st_nlink != 1
                or opened.st_uid != os.getuid() or stat.S_IMODE(opened.st_mode) != 0o400
                or (opened.st_dev, opened.st_ino) != (sealed.st_dev, sealed.st_ino)
                or (named.st_dev, named.st_ino) != (opened.st_dev, opened.st_ino)
                or opened.st_size != sealed.st_size
                or not 0 < opened.st_size <= BUILD_CONTEXT_BYTES_LIMIT):
            raise base.Refused("build input identity changed before sealing")
        unlink_attempted = True
        unlink_owned_build_input(directory, filename, descriptor)
        os.close(descriptor)
        descriptor = None
        with os.fdopen(reader, "rb", closefd=False) as stream:
            yield stream
    finally:
        try:
            if descriptor is not None and not unlink_attempted:
                unlink_attempted = True
                unlink_owned_build_input(directory, filename, descriptor)
        finally:
            if reader is not None:
                os.close(reader)
            if descriptor is not None:
                os.close(descriptor)
            os.close(directory)

def elf_architecture(path):
    with path.open("rb") as stream:
        header = stream.read(64)
    if len(header) != 64 or header[:4] != b"\x7fELF" or header[4] != 2 or header[5] not in (1, 2):
        raise base.Refused("runner artifacts must be Linux ELF64, not host binaries")
    machine = int.from_bytes(header[18:20], "little" if header[5] == 1 else "big")
    if machine not in (62, 183):
        raise base.Refused("unsupported Linux artifact architecture")
    return "amd64" if machine == 62 else "arm64"


def seal(source, artifacts):
    manifest = json.loads((source / ".isolated-source.json").read_text())
    verify_source(source, manifest)
    attested_sources = {item["path"] for item in manifest["files"]}
    required_sources = {
        "tests/integration/go.mod",
        "tests/integration/go.sum",
        "tests/integration/capabilities_discovery_test.go",
        "tests/integration/internal/await/await.go",
        "shared/secretmaterial/go.mod",
    }
    if not required_sources.issubset(attested_sources) or not any(
            path.startswith("tests/integration/") and path.endswith("_test.go")
            for path in attested_sources):
        raise base.Refused("capabilities integration module sources are not attested")
    integration_sources = [item for item in manifest["files"]
                           if item["path"].startswith(("tests/integration/", "shared/secretmaterial/"))]
    values = {}
    for role in ("api", "cli", "git", CAPABILITIES_TEST_ARTIFACT):
        program = artifacts / role
        if not 0 < program.stat().st_size <= 256 << 20:
            raise base.Refused("invalid artifact size")
        values[role] = {"sha256": base.digest(program), "bytes": program.stat().st_size,
                        "architecture": elf_architecture(program),
                        "buildKind": ("repository-owned-rbac" if role == "api"
                                      else "repository-owned-integration"
                                      if role == CAPABILITIES_TEST_ARTIFACT else "repository-release")}
    if len({value["architecture"] for value in values.values()}) != 1:
        raise base.Refused("mixed artifact architectures")
    document = {"schemaVersion": 1, "sourceSHA256": manifest["sourceSHA256"],
                "sourceRevision": manifest["sourceRevision"], "workingTreeSnapshot": True,
                "integrationSourceSHA256": manifest_hash(integration_sources),
                "profiled": False, "artifacts": values,
                "goToolchain": (artifacts / "go-toolchain").read_text().strip(),
                "rustToolchain": (artifacts / "rust-toolchain").read_text().strip()}
    if manifest.get("goDependenciesSHA256"):
        document["goDependenciesSHA256"] = manifest["goDependenciesSHA256"]
    if manifest.get("cargoDependenciesSHA256"):
        document["cargoDependenciesSHA256"] = manifest["cargoDependenciesSHA256"]
    base.private_write(artifacts / "attestation.json", json.dumps(document))
    (artifacts / "attestation.json").chmod(0o444)


def cached_image(root, reference):
    if not reference or not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_./:@-]{0,255}", reference):
        raise base.Refused("explicit local image reference required")
    images = json.loads(base.docker(root, "image", "inspect", reference))
    if (len(images) != 1 or images[0].get("Os") != "linux"
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", images[0]["Id"])):
        raise base.Refused("expected one cached Linux image")
    return images[0]


def inspect_runner(root, record, role="runtime", *, deadline=None):
    identifier = record["runner" if role == "runtime" else "export"]
    if not isinstance(identifier, str) or not re.fullmatch(r"[0-9a-f]{64}", identifier):
        raise base.Refused("runner requires an exact Docker ID")
    items = json.loads(base.docker(root, "container", "inspect", identifier,
                                 **({"deadline": deadline} if deadline is not None else {})))
    if len(items) != 1:
        raise base.Refused("ambiguous runner identity")
    item = items[0]
    labels = item["Config"].get("Labels", {})
    expected_mounts = [] if role == "export" else [(str(root / "runtime"), str(IMAGE_ROOT / ".gitstore"))]
    mounts = [(mount.get("Source"), mount.get("Destination")) for mount in item.get("Mounts", [])
              if mount.get("Type") == "bind" and mount.get("RW") is True]
    mode = "none" if role == "export" else record["network"]
    networks = {network.get("NetworkID") for network in item.get("NetworkSettings", {}).get("Networks", {}).values()
                if network.get("NetworkID")}
    if (item["Id"] != identifier or item["Image"] != record["runnerImage"]
            or item["Name"] != "/" + record["name"] + ("-runtime" if role == "runtime" else "-export")
            or labels.get(base.LABEL) != record["owner"] or labels.get(ROLE_LABEL) != role
            or not base.intent_matches(record, "runner" if role == "runtime" else "export", labels)
            or labels.get(SOURCE_LABEL) != record["sourceSHA256"]
            or item["HostConfig"].get("Privileged") or item["HostConfig"].get("PidMode", "")
            or item["HostConfig"].get("NetworkMode") != mode
            or item["HostConfig"].get("ReadonlyRootfs") is not True
            or mounts != expected_mounts or len(item.get("Mounts", [])) != len(expected_mounts)
            or networks - ({record["network"]} if role == "runtime" else set())
            or (role == "runtime" and item["State"]["Running"] and networks != {record["network"]})):
        raise base.Refused("runner ownership, confinement or mounts changed")
    intent = record.get("creationIntents", {}).get("runner" if role == "runtime" else "export")
    if intent and (item["Config"].get("Cmd") or []) != intent["command"]:
        raise base.Refused("runner command differs from durable creation intent")
    if role == "runtime":
        if (item["Config"].get("User") != str(os.getuid()) + ":" + str(os.getgid())
                or item["HostConfig"].get("CapDrop") != ["ALL"]
                or not any(option in ("no-new-privileges", "no-new-privileges:true")
                           for option in item["HostConfig"].get("SecurityOpt", []))):
            raise base.Refused("runtime user or capability boundary changed")
        info = (root / "runtime").stat()
        if ((root / "runtime").is_symlink()
                or [info.st_dev, info.st_ino] != record["runtimeStorage"]):
            raise base.Refused("runtime storage identity changed")
        if item["HostConfig"].get("PortBindings") not in (None, {}):
            raise base.Refused("runner must not publish host ports")
        if item["State"]["Running"] and item["NetworkSettings"].get("Ports") not in (None, {}):
            raise base.Refused("live runner unexpectedly publishes ports")
    return item


def docker_attestation_archive(root, identifier):
    record = base.load(root)
    daemon = record.get("daemon", {})
    if not isinstance(daemon, dict):
        raise base.Refused("invalid Docker daemon receipt")
    daemon = base.daemon_configuration(daemon.get("host"), daemon.get("id"))
    identity = base.pinned_socket_identity(root, record)
    env = base.environment(root)
    prefix = ["docker", "--config", str(root / "docker"), "--host", "unix://daemon.sock"]
    try:
        observed = base.command([*prefix, "info", "--format", "{{.ID}}"], env=env,
                                timeout=10, cwd=root).decode().strip()
    except subprocess.TimeoutExpired:
        raise base.Refused("Docker operation timed out; retain all resources") from None
    if observed != daemon["id"] or identity != base.pinned_socket_identity(root, record):
        raise base.Refused("Docker daemon identity or socket changed")
    deadline = time.monotonic() + 60
    child = subprocess.Popen(
        [*prefix, "cp", identifier + ":/opt/fixture/artifacts/attestation.json", "-"],
        env=env, cwd=root, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL)
    output = bytearray()
    try:
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0 or not select.select([child.stdout], [], [], remaining)[0]:
                raise base.Refused("Docker operation timed out; retain all resources")
            chunk = os.read(child.stdout.fileno(), min(65536, (2 << 20) + 1 - len(output)))
            if not chunk:
                break
            output.extend(chunk)
            if len(output) > 2 << 20:
                raise base.Refused("artifact attestation archive exceeds bound")
        try:
            code = child.wait(timeout=base.deadline_timeout(deadline, 60))
        except subprocess.TimeoutExpired:
            raise base.Refused("Docker operation timed out; retain all resources") from None
        if code:
            raise base.Refused("command failed: docker")
        base.deadline_timeout(deadline, 60)
        return bytes(output)
    finally:
        if child.poll() is None:
            try:
                child.kill()
            except ProcessLookupError:
                pass
            child.wait()
        child.stdout.close()


def export_attestation(root, record):
    previous = record.get("creationIntents", {}).get("export")
    if previous:
        if (previous.get("state") != "removed" or not isinstance(previous.get("id"), str)
                or not re.fullmatch(r"[0-9a-f]{64}", previous["id"])
                or base.resource_ids(root, "export", identifier=previous["id"])):
            raise base.Refused("previous artifact export has not been safely removed")
        del record["creationIntents"]["export"]
    created = base.create_owned(
        root, record, "export", ["container", "create", "--name", record["name"] + "-export",
                                "--label", base.LABEL + "=" + record["owner"], "--label", ROLE_LABEL + "=export",
                                "--read-only", "--network", "none", "--pull", "never", record["runnerImage"]],
        lambda root, candidate: inspect_runner(root, candidate, "export"))
    if inspect_runner(root, record, "export")["State"]["Running"]:
        raise base.Refused("artifact export container must remain stopped")
    archive = docker_attestation_archive(root, created)
    try:
        with tarfile.open(fileobj=io.BytesIO(archive)) as bundle:
            members = bundle.getmembers()
            if len(members) != 1 or not members[0].isfile() or members[0].size > 1 << 20:
                raise base.Refused("unsafe artifact attestation archive")
            return json.loads(bundle.extractfile(members[0]).read())
    except (tarfile.TarError, ValueError, UnicodeDecodeError) as error:
        raise base.Refused("invalid artifact attestation archive") from error


def remove_export(root, record):
    item = inspect_runner(root, record, "export")
    if item["State"]["Running"]:
        raise base.Refused("artifact export container must remain stopped")
    base.docker(root, "container", "rm", record["export"])
    record["export"] = None
    record["creationIntents"]["export"]["state"] = "removed"
    base.save(root, record)


def validate_attestation(attestation, manifest, record, architecture):
    try:
        valid = (attestation.get("schemaVersion") == 1 and attestation.get("workingTreeSnapshot") is True
            and attestation.get("sourceRevision") == manifest["sourceRevision"]
            and attestation["sourceSHA256"] == record["sourceSHA256"] and attestation["profiled"] is False
            and attestation.get("integrationSourceSHA256") == manifest_hash([
                item for item in manifest["files"]
                if item["path"].startswith(("tests/integration/", "shared/secretmaterial/"))])
            and attestation.get("goDependenciesSHA256") == record.get("goDependenciesSHA256")
            and attestation.get("cargoDependenciesSHA256") == record.get("cargoDependenciesSHA256")
            and set(attestation["artifacts"]) == {"api", "cli", "git", CAPABILITIES_TEST_ARTIFACT}
            and all(value["architecture"] == architecture
                   and isinstance(value.get("sha256"), str) and re.fullmatch(r"[0-9a-f]{64}", value["sha256"])
                   and type(value.get("bytes")) is int and 0 < value["bytes"] <= 256 << 20
                   and value.get("buildKind") == ("repository-owned-rbac" if role == "api"
                                                  else "repository-owned-integration"
                                                  if role == CAPABILITIES_TEST_ARTIFACT
                                                  else "repository-release")
                   for role, value in attestation["artifacts"].items()))
    except (AttributeError, KeyError, TypeError):
        valid = False
    if not valid:
        raise base.Refused("artifact build attestation does not match source/platform")


def bind_start_attestation(root, record, manifest, image):
    if (image.get("Id") != record["runnerImage"]
            or not re.fullmatch(r"sha256:[0-9a-f]{64}", record["runnerImage"])
            or image.get("Config", {}).get("Labels", {}).get(SOURCE_LABEL) != record["sourceSHA256"]):
        raise base.Refused("runner image identity or source label differs")
    attestation = export_attestation(root, record)
    validate_attestation(attestation, manifest, record, image["Architecture"])
    if json.dumps(attestation, sort_keys=True, separators=(",", ":")) != json.dumps(
            record["attestation"], sort_keys=True, separators=(",", ":")):
        raise base.Refused("runner image attestation differs from receipt")
    remove_export(root, record)


def build(root, record, api_image, git_image, runner_image):
    if (record["state"] != "prepared" or any(record.get(key) for key in ("container", "runner", "network", "export", "volume"))
            or any(intent.get("state") == "pending" for intent in record.get("creationIntents", {}).values())):
        raise base.Refused("build requires an unused prepared fixture")
    source, manifest = snapshot(root, record)
    with sealed_build_input(root, source, manifest) as archive:
        references = [api_image, git_image, runner_image]
        images = [cached_image(root, reference) for reference in references]
        if len({image["Architecture"] for image in images}) != 1:
            raise base.Refused("builder and runtime image architectures differ")
        channel = base.tomllib.loads((source / "rust-toolchain.toml").read_text())["toolchain"]["channel"]
        if not re.fullmatch(r"[A-Za-z0-9.-]+", channel):
            raise base.Refused("invalid pinned Rust toolchain")
        output = root / ("image-" + uuid.uuid4().hex)
        cargo_pins = (cargo_dependency_pins(source) if any(
            item["path"] == "gitstore-git-service/Cargo.lock" for item in manifest["files"]) else None)
        base.docker(root, "build", "--network=none", "--pull=false", "--platform", "linux/" + images[2]["Architecture"],
                    "--build-arg", "API_BUILDER_IMAGE=" + images[0]["Id"], "--build-arg", "GIT_BUILDER_IMAGE=" + images[1]["Id"],
                    "--build-arg", "RUNNER_BASE_IMAGE=" + images[2]["Id"], "--build-arg", "RUST_TOOLCHAIN=" + channel,
                    "--build-arg", "SOURCE_SHA256=" + manifest["sourceSHA256"], "--iidfile", str(output),
                    "--file", "source/docker/isolated-runner.Dockerfile", "-",
                    data=archive, offline_build=True, cargo_pins=cargo_pins)
    identifier = output.read_text().strip()
    if not re.fullmatch(r"sha256:[0-9a-f]{64}", identifier):
        raise base.Refused("build did not produce an exact image ID")
    record["runnerImage"] = identifier
    base.save(root, record)
    snapshot(root, record)
    if [cached_image(root, reference)["Id"] for reference in references] != [image["Id"] for image in images]:
        raise base.Refused("builder image changed during build")
    attestation = export_attestation(root, record)
    validate_attestation(attestation, manifest, record, images[2]["Architecture"])
    record["attestation"] = attestation
    base.save(root, record)
    remove_export(root, record)


def control(root, record, method, *, deadline=None):
    if method not in ("status", "shutdown", "capabilities-discovery"):
        raise base.Refused("unsupported runtime control method")
    inspect_runner(root, record, **({"deadline": deadline} if deadline is not None else {}))
    value = base.docker(root, "exec", "--interactive", record["runner"], "python3",
                        str(IMAGE_ROOT / "scripts/isolated-runner.py"), "control", "--root",
                        str(IMAGE_ROOT / ".gitstore" / ("runtime-" + record["owner"])),
                        data=json.dumps({"method": method, "owner": record["owner"]}).encode(),
                        **({"deadline": deadline} if deadline is not None else {}))
    try:
        response = json.loads(value)
    except (ValueError, UnicodeDecodeError):
        raise base.Refused("invalid runtime control response") from None
    if not isinstance(response, dict) or response.get("owner") != record["owner"] or response.get("error"):
        raise base.Refused("runtime control response does not match owner")
    return response


def validate_capabilities_test_environment(root, record, *, container_root=None):
    runtime_root = root
    container_root = container_root or runtime_root
    values = json.loads(read_private(runtime_root / "test-environment.json"))
    if not isinstance(values, dict) or not record.get("namespace"):
        raise base.Refused("isolated integration prerequisites are incomplete")
    expected = {
        "RBAC_TEST_API_A": f"http://127.0.0.1:{record['ports'][2]}",
        "RBAC_TEST_API_B": f"http://127.0.0.1:{record['ports'][6]}",
        "RBAC_TEST_GIT_URL": f"http://127.0.0.1:{record['ports'][3]}",
        "RBAC_TEST_NAMESPACE": record["namespace"],
        "RBAC_TEST_TOKEN_FILE": str(container_root / "admin-token"),
        "CAPABILITIES_DISCOVERY_TEST_METADATA_CONTROL_ORIGIN":
            f"http://127.0.0.1:{record['ports'][1]}",
    }
    if any(values.get(key) != value for key, value in expected.items()):
        raise base.Refused("isolated integration prerequisites are incomplete")
    for filename in ("admin-token", "actor-token"):
        info = (runtime_root / filename).lstat()
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
                or info.st_mode & 0o077):
            raise base.Refused("isolated integration token file is not private")
        if not read_private(runtime_root / filename).strip():
            raise base.Refused("isolated integration token file is empty")
    if values["RBAC_TEST_API_A"] == values["RBAC_TEST_API_B"]:
        raise base.Refused("isolated integration requires distinct API endpoints")
    return expected


def capabilities_test_passed(returncode, output, overflow):
    lines = output.splitlines()
    return (returncode == 0 and not overflow
            and lines.count(("=== RUN   " + CAPABILITIES_TEST_NAME).encode()) == 1
            and sum(bool(re.fullmatch(
                rb"--- PASS: " + CAPABILITIES_TEST_NAME.encode() + rb" \([0-9.]+s\)", line))
                    for line in lines) == 1
            and b"PASS" in lines
            and not any(line.lstrip().startswith(b"--- SKIP:") for line in lines))


def collect_capabilities_output(child, output, overflow, eof):
    for _ in range(0 if eof else 16):
        try:
            chunk = os.read(child.stdout.fileno(), 65536)
        except BlockingIOError:
            break
        if not chunk:
            child.stdout.close()
            return overflow, True
        remaining = 65536 - len(output)
        output.extend(chunk[:remaining])
        overflow |= len(chunk) > remaining
    return overflow, eof


def start_capabilities_test_child(root, record, children, handles):
    values = validate_capabilities_test_environment(root, record)
    test_program = root / CAPABILITIES_TEST_ARTIFACT
    if base.digest(test_program) != record["artifacts"][CAPABILITIES_TEST_ARTIFACT]:
        raise base.Refused("owned integration artifact changed")
    env = base.environment(root)
    env.update(values)
    env.update(CAPABILITIES_DISCOVERY_TEST_RUN="1",
               CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT="1",
               RBAC_TEST_RUN="1", RBAC_TEST_OWNED_DEPLOYMENT="1")
    child = subprocess.Popen(
        [str(test_program), "-test.run=^" + CAPABILITIES_TEST_NAME + "$",
         "-test.timeout=" + str(CAPABILITIES_TEST_TIMEOUT) + "s", "-test.count=1", "-test.v"],
        env=env, cwd=root, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL, start_new_session=True)
    children.append(child)
    try:
        handles.append((child, os.pidfd_open(child.pid, 0)))
        os.set_blocking(child.stdout.fileno(), False)
    except BaseException:
        try:
            child.terminate()
        except ProcessLookupError:
            pass
        child.wait(timeout=10)
        if not any(item is child for item, _ in handles):
            children.remove(child)
        child.stdout.close()
        raise
    return child


def run_capabilities_discovery(root, record):
    if any(os.environ.get(key) != "1" for key in (
            "CAPABILITIES_DISCOVERY_TEST_RUN", "CAPABILITIES_DISCOVERY_TEST_OWNED_DEPLOYMENT",
            "RBAC_TEST_RUN", "RBAC_TEST_OWNED_DEPLOYMENT")):
        raise base.Refused("isolated integration gates are incomplete")
    if record.get("state") != "started-unqualified":
        raise base.Refused("capabilities integration requires a ready isolated fixture")
    if CAPABILITIES_TEST_ARTIFACT not in record.get("attestation", {}).get("artifacts", {}):
        raise base.Refused("source-attested capabilities integration binary is unavailable")
    runtime_name = "runtime-" + record["owner"]
    validate_capabilities_test_environment(
        root / "runtime" / runtime_name, record,
        container_root=IMAGE_ROOT / ".gitstore" / runtime_name)
    deadline = time.monotonic() + CAPABILITIES_TEST_TIMEOUT + 60
    item = inspect_runner(root, record, deadline=deadline)
    if not item["State"]["Running"]:
        raise base.Refused("isolated runtime is not running")
    if not isinstance(record.get("network"), str) or not re.fullmatch(r"[0-9a-f]{64}", record["network"]):
        raise base.Refused("network receipt must contain an exact full ID")
    network = json.loads(base.docker(root, "network", "inspect", record["network"], deadline=deadline))
    if not base.network_owned(record, network):
        raise base.Refused("network ownership or membership no longer matches")
    response = control(root, record, "capabilities-discovery", deadline=deadline)
    if response.get("state") != "running":
        raise base.Refused("capabilities integration could not start; verify fixture grants")
    delay = 0.2
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise base.Refused("capabilities integration exceeded its bounded test deadline")
        status = control(root, record, "status", deadline=deadline)
        test_state = status.get("capabilitiesDiscoveryTest")
        if test_state == "passed":
            return
        if test_state == "failed":
            raise base.Refused("capabilities integration failed; verify token grants and provider prerequisites")
        if test_state != "running":
            raise base.Refused("capabilities integration lost its recorded run state")
        time.sleep(min(delay, remaining))
        delay = min(delay * 2, 5)


def start(root, record, scylla_image):
    if record["state"] != "prepared" or "attestation" not in record or any(
            record.get(key) for key in ("container", "runner", "network", "export", "volume")) or any(
            intent.get("state") == "pending" for intent in record.get("creationIntents", {}).values()):
        raise base.Refused("start requires a completed owned image build and unused fixture")
    runtime_uid = os.getuid()
    if runtime_uid == 0:
        raise base.Refused("isolated runtime requires a non-root host UID")
    _, manifest = snapshot(root, record)
    runtime_image = cached_image(root, record["runnerImage"])
    bind_start_attestation(root, record, manifest, runtime_image)
    record["image"] = cached_image(root, scylla_image)["Id"]
    base.create_owned(root, record, "volume", [
        "volume", "create", "--driver", "local", "--label", base.LABEL + "=" + record["owner"],
        base.creation_name(record, "volume")], base.inspect_volume)
    runtime_info = (root / "runtime").stat()
    record["runtimeStorage"] = [runtime_info.st_dev, runtime_info.st_ino]
    base.create_network(root, record)
    base.create_owned(root, record, "container", [
        "container", "create", "--name", record["name"], "--label", base.LABEL + "=" + record["owner"],
        "--network", record["network"], "--user", "0:0", "--mount",
        f"type=volume,source={record['volume']},target=/var/lib/scylla", "--pull", "never", record["image"],
        "--developer-mode=1", "--overprovisioned=1", "--smp=1", "--memory=2G"], base.inspect_container)
    base.inspect_container(root, record)
    base.inspect_network(root, record)
    base.docker(root, "container", "start", record["container"])
    deadline = time.monotonic() + 300
    while True:
        if not base.inspect_container(root, record)["State"]["Running"]:
            raise base.Refused("owned datastore exited")
        try:
            base.docker(root, "container", "exec", record["container"], "cqlsh", record["name"], "-e", "DESCRIBE CLUSTER")
            break
        except base.Refused:
            if time.monotonic() >= deadline:
                raise
            time.sleep(1)
    base.docker(root, "container", "exec", record["container"], "cqlsh", record["name"], "-e",
                "CREATE KEYSPACE gitstore_isolated_" + record["owner"]
                + " WITH replication = {'class':'NetworkTopologyStrategy','replication_factor':1}"
                  " AND durable_writes=true")
    ports, reservations = base.reserve_ports(10)
    try:
        record["ports"] = ports
        base.private_write(root / "runtime/control-token", secrets.token_urlsafe(40))
        base.private_write(root / "runtime/input.json", json.dumps({
            "owner": record["owner"], "ports": ports, "scylla": record["name"] + ":9042",
            "attestation": record["attestation"],
        }))
        args = ["container", "create", "--name", record["name"] + "-runtime",
                "--label", base.LABEL + "=" + record["owner"], "--label", ROLE_LABEL + "=runtime",
                "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
                "--user", str(runtime_uid) + ":" + str(os.getgid()), "--network", record["network"],
                "--mount", f"type=bind,source={root / 'runtime'},target={IMAGE_ROOT / '.gitstore'}",
                "--env", "PYTHONDONTWRITEBYTECODE=1", "--pull", "never"]
        args.extend([record["runnerImage"], "--root",
                     str(IMAGE_ROOT / ".gitstore" / ("runtime-" + record["owner"]))])
        base.create_owned(root, record, "runner", args, inspect_runner)
        inspect_runner(root, record)
        base.inspect_network(root, record)
        for reservation in reservations:
            reservation.close()
        base.docker(root, "container", "start", record["runner"])
    finally:
        for reservation in reservations:
            reservation.close()
    deadline = time.monotonic() + 1300
    while time.monotonic() < deadline:
        item = inspect_runner(root, record)
        if not item["State"]["Running"]:
            raise base.Refused("owned Linux runtime exited")
        observation = control(root, record, "status")
        if observation["state"] == "started-unqualified":
            processes = observation.get("processes", [])
            if (len(processes) != 4 or sorted(item["executable"] for item in processes) != ["api", "api", "git", "python"]
                    or any(item["state"] != "live" for item in processes) or not observation.get("gitReady")):
                raise base.Refused("runtime did not prove the complete live native topology")
            base.inspect_container(root, record)
            base.inspect_network(root, record)
            record["state"] = "started-unqualified"
            base.save(root, record)
            return
        if observation["state"] not in ("starting", "prepared", "busy"):
            raise base.Refused("runtime failed before readiness; retain all ownership receipts")
        time.sleep(0.2)
    raise base.Refused("runtime startup deadline exceeded")


def recover_creations(root, record):
    intents = record.get("creationIntents", {})
    validators = {"volume": base.inspect_volume, "network": base.inspect_network, "container": base.inspect_container,
                  "runner": inspect_runner, "export": lambda root, value: inspect_runner(root, value, "export")}
    candidate = copy.deepcopy(record)
    additional_networks = []
    pending = [key for key in validators if intents.get(key, {}).get("state") == "pending"]
    for key in pending:
        base.creation_args(record, key)
        if key == "runner":
            path = root / "runtime"
            info = path.lstat()
            expected = record["runtimeStorage"]
            if not stat.S_ISDIR(info.st_mode) or [info.st_dev, info.st_ino] != expected:
                raise base.Refused("pending creation storage identity changed")
        identifiers = base.resource_ids(root, key, name=intents[key]["name"])
        if not identifiers:
            raise base.AmbiguousCreation("pending creation is not visible; retain its intent and resources")
        candidate[key] = identifiers[0]
        if key == "network":
            additional_networks = identifiers[1:]
    for key in pending:
        validators[key](root, candidate)
    if pending and candidate["network"]:
        base.inspect_network(root, candidate)
    for identifier in additional_networks:
        extra = copy.deepcopy(candidate)
        extra["network"] = identifier
        base.inspect_network(root, extra)
    for key in pending:
        record[key] = candidate[key]
        intents[key]["state"], intents[key]["id"] = "recorded", candidate[key]
        if key == "network" and additional_networks:
            intents[key]["additionalIDs"] = additional_networks
    if pending:
        base.save(root, record)
    for key, intent in intents.items():
        if intent["state"] == "recorded" and record.get(key):
            if not base.resource_ids(root, key, identifier=record[key]):
                if key == "volume":
                    raise base.Refused("retained datastore volume is missing")
                record[key] = None
                intent["state"] = "removed"
                base.save(root, record)


def stop(root, record, remove):
    recover_creations(root, record)
    if record.get("volume"):
        base.inspect_volume(root, record)
    if record["network"]:
        base.inspect_network(root, record)
    if record["container"]:
        base.inspect_container(root, record)
    if record["export"]:
        item = inspect_runner(root, record, "export")
        if item["State"]["Running"]:
            raise base.Refused("export unexpectedly running")
    if record["runner"]:
        deadline = time.monotonic() + 45
        item = inspect_runner(root, record, deadline=deadline)
        base.deadline_timeout(deadline, 45)
        if item["State"]["Running"]:
            acknowledged, delay = False, 0.05
            while item["State"]["Running"]:
                observation = control(root, record, "status" if acknowledged else "shutdown", deadline=deadline)
                remaining = base.deadline_timeout(deadline, 45)
                if observation["state"] == "cleanup-refused":
                    raise base.Refused("runtime refused native cleanup; retain all resources")
                if not acknowledged:
                    if observation["state"] == "stopping":
                        acknowledged = True
                    elif observation["state"] != "busy":
                        raise base.Refused("runtime did not acknowledge shutdown; retain all resources")
                time.sleep(min(delay, remaining))
                delay = min(delay * 2, 0.2)
                base.deadline_timeout(deadline, 45)
                item = inspect_runner(root, record, deadline=deadline)
                base.deadline_timeout(deadline, 45)
    if record["container"] and base.inspect_container(root, record)["State"]["Running"]:
        base.docker(root, "container", "kill", "--signal=TERM", record["container"])
        deadline = time.monotonic() + 45
        while time.monotonic() < deadline:
            if not base.inspect_container(root, record)["State"]["Running"]:
                break
            time.sleep(0.2)
        else:
            raise base.Refused("datastore did not exit gracefully; no forced cleanup")
    if remove:
        for key, role in (("export", "export"), ("runner", "runtime"), ("container", "datastore")):
            if record[key]:
                item = base.inspect_container(root, record) if role == "datastore" else inspect_runner(root, record, role)
                if item["State"]["Running"]:
                    raise base.Refused("refusing to remove a running owned container")
                base.docker(root, "container", "rm", record[key])
                record[key] = None
                if key in record.get("creationIntents", {}):
                    record["creationIntents"][key]["state"] = "removed"
                base.save(root, record)
        if record["network"]:
            base.inspect_network(root, record)
            base.docker(root, "network", "rm", record["network"])
            record["network"] = None
            if "network" in record.get("creationIntents", {}):
                record["creationIntents"]["network"]["state"] = "removed"
            base.save(root, record)
        network_intent = record.get("creationIntents", {}).get("network", {})
        for identifier in list(network_intent.get("additionalIDs", [])):
            if base.resource_ids(root, "network", identifier=identifier):
                extra = copy.deepcopy(record)
                extra["network"] = identifier
                base.inspect_network(root, extra)
                base.docker(root, "network", "rm", identifier)
            network_intent["additionalIDs"].remove(identifier)
            base.save(root, record)
    record["state"] = "stopped"
    base.save(root, record)


def status(root, record):
    pending = [key for key, intent in record.get("creationIntents", {}).items() if intent["state"] == "pending"]
    if pending:
        return {"state": "creation-ambiguous", "qualification": False, "pendingCreations": pending}
    if not record["runner"]:
        return {"state": record["state"], "qualification": False}
    item = inspect_runner(root, record)
    if not item["State"]["Running"]:
        return {"state": "runtime-exited", "qualification": False}
    response = control(root, record, "status")
    states = ("starting", "prepared", "busy", "started-unqualified", "not-ready", "failed",
              "cleanup-refused", "stopped", "stopping")
    stages = ("source-verification", "artifact-verification", "identity-preparation", "issuer-start",
              "issuer-readiness", "git-start", "api-0-start", "api-1-start", "api-0-readiness",
              "api-1-readiness", "git-readiness", "identity-login", "topology-verification",
              "readiness-publication", "runtime-monitor")
    processes = response.get("processes", [])
    if (response.get("state") not in states
            or response.get("qualification", False) is not False
            or ("name" in response and response["name"] != record.get("name", response["name"]))
            or response.get("failureStage", "source-verification") not in stages
            or response.get("failureKind", "refused") not in
            ("permission", "refused", "timeout", "os-error", "unexpected")
            or response.get("capabilitiesDiscoveryTest", "running") not in ("running", "passed", "failed")
            or type(response.get("gitReady", False)) is not bool
            or type(response.get("liveProcesses", 0)) is not int
            or not 0 <= response.get("liveProcesses", 0) <= 4
            or not isinstance(processes, list) or len(processes) > 4
            or any(not isinstance(item, dict) or set(item) != {"pid", "executable", "state"}
                   or type(item["pid"]) is not int or item["pid"] < 1
                   or item["executable"] not in ("api", "git", "python")
                   or item["state"] not in ("live", "exited", "unverified") for item in processes)):
        raise base.Refused("invalid runtime status")
    fields = ("owner", "state", "name", "qualification", "processes", "liveProcesses", "gitReady",
              "failureStage", "failureKind", "capabilitiesDiscoveryTest")
    return {field: response[field] for field in fields if field in response}


class Shutdown(Exception):
    pass


def start_runtime_child(root, record, role, args, env, children, handles):
    spawned = None
    def retain(child):
        nonlocal spawned
        spawned = child
        children.append(child)
        handles.append((child, os.pidfd_open(child.pid, 0)))
    try:
        return base.start_process(root, record, role, args, env,
                                  program=sys.executable if role == "python" else None, on_spawn=retain)
    except BaseException:
        # Popen sets returncode only after reaping; never forget a potentially live child.
        if (spawned is not None and type(spawned.returncode) is int
                and not any(child is spawned for child, _ in handles)):
            children.remove(spawned)
        raise


def runtime(root):
    base.require_native_startup()
    os.environ.clear()
    os.environ.update(PATH="/usr/local/bin:/usr/bin:/bin", HOME=str(root / "home"),
                      TMPDIR=str(root / "scratch"), PYTHONDONTWRITEBYTECODE="1")
    base.REPO = IMAGE_ROOT
    base.checked_root(root)
    input_value = json.loads(read_private(root.parent / "input.json"))
    token = read_private(root.parent / "control-token").decode()
    owner = input_value["owner"]
    if (not re.fullmatch(r"[0-9a-f]{32}", owner) or root.name != "runtime-" + owner
            or len(input_value["ports"]) != 10 or len(set(input_value["ports"])) != 10
            or any(type(port) is not int or not 1024 <= port <= 65535 for port in input_value["ports"])
            or input_value["scylla"] != "gitstore-isolated-" + owner + ":9042"):
        raise base.Refused("invalid runtime input")
    artifacts = IMAGE_ARTIFACTS
    root.mkdir(mode=0o700)
    info = root.stat()
    record = {"schemaVersion": base.VERSION, "owner": owner, "root": str(root), "device": info.st_dev,
              "inode": info.st_ino, "uid": os.getuid(), "name": "gitstore-isolated-" + owner,
              "admin": "admin-" + owner, "actor": "actor-" + owner, "namespace": "isolated-" + owner,
              "repository": "catalog", "audience": "https://isolated.example.test/" + owner,
              "container": None, "network": None, "processes": [], "artifacts": {},
              "ports": input_value["ports"], "state": "starting", "containerized": True}
    base.private_write(root / "owner", owner)
    base.private_write(root / "lock", "")
    base.save(root, record)
    server = socket.socket(socket.AF_UNIX)
    server.bind(str(root / "control.sock"))  # Exclusive bind: never unlink an existing socket.
    server.listen(4)
    children = []
    handles = []
    requested = False
    capabilities_test_child = None
    capabilities_test_output = bytearray()
    capabilities_test_overflow = False
    capabilities_test_eof = False

    def request_shutdown(*_):
        nonlocal requested
        requested = True

    def update_capabilities_test():
        nonlocal capabilities_test_overflow, capabilities_test_eof
        if capabilities_test_child is None or record.get("capabilitiesDiscoveryTest", {}).get("state") != "running":
            return
        capabilities_test_overflow, capabilities_test_eof = collect_capabilities_output(
            capabilities_test_child, capabilities_test_output, capabilities_test_overflow, capabilities_test_eof)
        if capabilities_test_child.poll() is None or not capabilities_test_eof:
            return
        returncode = capabilities_test_child.wait()
        record["capabilitiesDiscoveryTest"] = {
            "state": "passed" if capabilities_test_passed(
                returncode, capabilities_test_output, capabilities_test_overflow) else "failed",
        }
        capabilities_test_output.clear()
        base.save(root, record)

    def start_capabilities_test():
        nonlocal capabilities_test_child
        if capabilities_test_child is not None or "capabilitiesDiscoveryTest" in record:
            raise base.Refused("capabilities integration may run only once")
        capabilities_test_child = start_capabilities_test_child(root, record, children, handles)
        record["capabilitiesDiscoveryTest"] = {"state": "running"}
        base.save(root, record)

    signal.signal(signal.SIGTERM, request_shutdown)
    signal.signal(signal.SIGINT, request_shutdown)
    def pump(block=False):
        if select.select([server], [], [], 1 if block else 0)[0]:
            connection, _ = server.accept()
            with connection:
                connection.settimeout(2)
                try:
                    with connection.makefile("rb") as stream:
                        message = json.loads(stream.readline(65537))
                    authorized = (isinstance(message, dict) and set(message) == {"token", "method", "owner"}
                                  and message["owner"] == owner and isinstance(message["token"], str)
                                  and hmac.compare_digest(message["token"], token)
                                  and message["method"] in ("status", "shutdown", "capabilities-discovery"))
                except (ValueError, TypeError, TimeoutError, ConnectionError):
                    authorized = False
                if not authorized:
                    response = {"error": "unauthorized"}
                else:
                    if message["method"] == "shutdown":
                        request_shutdown()
                        response = {"state": "stopping"}
                    elif message["method"] == "capabilities-discovery":
                        if record["state"] != "started-unqualified":
                            response = {"state": "test-refused"}
                        else:
                            try:
                                start_capabilities_test()
                                response = {"state": "running"}
                            except (base.Refused, OSError, ValueError, KeyError, subprocess.SubprocessError):
                                response = {"state": "test-refused"}
                    else:
                        update_capabilities_test()
                        response = ({"state": record["state"], "qualification": False}
                                    if record["state"] in ("failed", "cleanup-refused")
                                    else base.deployment_status(root, record))
                        if "capabilitiesDiscoveryTest" in record:
                            response["capabilitiesDiscoveryTest"] = record["capabilitiesDiscoveryTest"]["state"]
                        if "failureStage" in record:
                            response.update(failureStage=record["failureStage"], failureKind=record["failureKind"])
                    response["owner"] = owner
                try:
                    connection.sendall(json.dumps(response).encode() + b"\n")
                except (BrokenPipeError, ConnectionResetError):
                    pass
        update_capabilities_test()
        if requested:
            raise Shutdown()
    stage = "source-verification"
    try:
        manifest = json.loads((IMAGE_ROOT / ".isolated-source.json").read_text())
        verify_source(IMAGE_ROOT, manifest, runtime_storage=True)
        stage = "artifact-verification"
        attestation = json.loads((artifacts / "attestation.json").read_text())
        if (attestation != input_value["attestation"] or attestation["sourceSHA256"] != manifest["sourceSHA256"]
                or attestation.get("goDependenciesSHA256") != manifest.get("goDependenciesSHA256")
                or attestation.get("cargoDependenciesSHA256") != manifest.get("cargoDependenciesSHA256")):
            raise base.Refused("runtime artifact attestation differs")
        for directory in ("home", "scratch", "repos"):
            (root / directory).mkdir(mode=0o700)
        for role in ("api", "cli", "git"):
            source = artifacts / role
            proof = attestation["artifacts"][role]
            if (base.digest(source) != proof["sha256"] or source.stat().st_size != proof["bytes"]
                    or elf_architecture(source) != proof["architecture"]):
                raise base.Refused("runtime program bytes differ")
            shutil.copyfile(source, root / role)
            (root / role).chmod(0o700)
            record["artifacts"][role] = proof["sha256"]
        integration_proof = attestation["artifacts"][CAPABILITIES_TEST_ARTIFACT]
        integration_source = artifacts / CAPABILITIES_TEST_ARTIFACT
        if (base.digest(integration_source) != integration_proof["sha256"]
                or integration_source.stat().st_size != integration_proof["bytes"]
                or elf_architecture(integration_source) != integration_proof["architecture"]):
            raise base.Refused("runtime integration artifact differs")
        shutil.copyfile(integration_source, root / CAPABILITIES_TEST_ARTIFACT)
        (root / CAPABILITIES_TEST_ARTIFACT).chmod(0o700)
        record["artifacts"][CAPABILITIES_TEST_ARTIFACT] = integration_proof["sha256"]
        for filename in ("rpc-secret", "jwt-secret", "admin-password", "actor-password"):
            base.private_write(root / filename, secrets.token_urlsafe(40))
        base.private_write(root / "policy.yaml", "apiVersion: rbac.authorization.gitstore.dev/v1beta1\n"
                           "kind: RbacLocalConfiguration\ndefaultDeny: true\nclusterRoles: {}\n")
        stage = "identity-preparation"
        for kind in ("admin", "actor"):
            pump()
            base.command([str(root / "cli"), "gitctl", "users", "add", "--file", str(root / "users.yaml"),
                          "--username", record[kind], "--email", record[kind] + "@example.test",
                          "--display-name", "Test identity", "--password-stdin"],
                         data=read_private(root / (kind + "-password")) + b"\n", env=base.environment(root))
        (root / "users.yaml").chmod(0o600)
        configurations = base.configuration(root, record, record["ports"], input_value["scylla"])
        for index, cfg in enumerate(configurations):
            base.private_write(root / f"api-{index}.toml", base.render_config(cfg))
        base.private_write(root / "issuer.py", Path(base.__file__).read_text())
        record["artifacts"]["python"] = base.digest(sys.executable)
        base.save(root, record)
        def spawn(role, args, env, public):
            pump()
            child = start_runtime_child(root, record, role, args, env, children, handles)
            record["processes"][-1]["publishedPorts"] = public
            base.save(root, record)
            return record["processes"][-1]
        stage = "issuer-start"
        issuer = spawn("python", [str(root / "issuer.py"), "_issuer", "--root", str(root)],
                       base.environment(root), [])
        stage = "issuer-readiness"
        base.await_endpoint(root, issuer, record["ports"][1], "/.well-known/openid-configuration", pump)
        stage = "git-start"
        git = spawn("git", ["--config-file", str(root / "api-0.toml")], base.environment(root), [])
        for index, offset in ((0, 2), (1, 6)):
            stage = ("api-0-start", "api-1-start")[index]
            env = base.environment(root)
            env.update(GITSTORE_RBAC_NATIVE_TEST_CONFIG=str(root / f"api-{index}.toml"),
                       GITSTORE_RBAC_NATIVE_TEST_OWNED="1")
            item = spawn("api", ["-test.run=^TestRBACNativeProcess$", "-test.timeout=0"], env,
                         [])
            stage = ("api-0-readiness", "api-1-readiness")[index]
            base.await_endpoint(root, item, record["ports"][offset], "/ready/admin", pump)
        stage = "git-readiness"
        base.await_endpoint(root, git, record["ports"][0], None, pump)
        stage = "identity-login"
        base.write_test_environment(root, record, record["ports"])
        stage = "topology-verification"
        if not all(base.process_owned(root, item) for item in record["processes"]) or not base.listener_owned(
                root, git, record["ports"][0]):
            raise base.Refused("native runtime lost liveness during setup")
        stage = "readiness-publication"
        record["state"] = "started-unqualified"
        base.save(root, record)
        stage = "runtime-monitor"
        while True:
            pump(True)
    except Shutdown:
        requested = True
    except Exception as error:
        record["state"] = "failed"
        record["failureStage"] = stage
        record["failureKind"] = ("permission" if isinstance(error, PermissionError)
                                 else "refused" if isinstance(error, base.Refused)
                                 else "timeout" if isinstance(error, (TimeoutError, subprocess.TimeoutExpired))
                                 else "os-error" if isinstance(error, OSError) else "unexpected")
        try:
            base.save(root, record)
        except Exception:
            pass
    # Never exit PID 1 while a child may still be live: namespace teardown
    # would forcibly kill it. Cleanup failures stay observable and fail closed.
    while True:
        try:
            if not requested:
                pump(True)
                continue
            if base.load(root)["owner"] != owner or len(handles) != len(children):
                raise base.Refused("native handle ownership incomplete")
            for _, descriptor in handles:
                try:
                    signal.pidfd_send_signal(descriptor, signal.SIGTERM)
                except ProcessLookupError:
                    pass
            deadline = time.monotonic() + 30
            for child, descriptor in handles:
                if not select.select([descriptor], [], [], max(0, deadline - time.monotonic()))[0]:
                    raise base.Refused("native child did not exit")
                child.wait(timeout=5)
            record["processes"] = []
            record["state"] = "stopped"
            base.save(root, record)
            for _, descriptor in handles:
                os.close(descriptor)
            server.close()
            return
        except Shutdown:
            requested = True
        except Exception:
            requested = False
            record["state"] = "cleanup-refused"
            try:
                base.save(root, record)
            except Exception:
                pass


def runtime_control(root):
    os.environ.clear()
    request = json.loads(sys.stdin.buffer.read(65537))
    if (not isinstance(request, dict) or set(request) != {"method", "owner"}
            or request["method"] not in ("status", "shutdown", "capabilities-discovery")
            or not isinstance(request["owner"], str) or not re.fullmatch(r"[0-9a-f]{32}", request["owner"])
            or root.name != "runtime-" + request["owner"]):
        raise base.Refused("invalid control request")
    request["token"] = read_private(root.parent / "control-token").decode()
    with socket.socket(socket.AF_UNIX) as connection:
        connection.settimeout(3)
        try:
            connection.connect(str(root / "control.sock"))
            connection.sendall(json.dumps(request).encode() + b"\n")
            data = connection.makefile("rb").readline(65537)
        except (FileNotFoundError, ConnectionRefusedError, TimeoutError):
            print(json.dumps({"owner": request["owner"], "state": "busy"}))
            return
    response = json.loads(data)
    if not isinstance(response, dict):
        raise base.Refused("invalid runtime control response")
    if response == {"error": "unauthorized"}:
        print(json.dumps(response))
        return
    states = ("starting", "prepared", "busy", "started-unqualified", "not-ready", "failed",
              "cleanup-refused", "stopped", "stopping", "running", "test-refused")
    stages = ("source-verification", "artifact-verification", "identity-preparation", "issuer-start",
              "issuer-readiness", "git-start", "api-0-start", "api-1-start", "api-0-readiness",
              "api-1-readiness", "git-readiness", "identity-login", "topology-verification",
              "readiness-publication", "runtime-monitor")
    processes = response.get("processes", [])
    if (response.get("owner") != request["owner"] or response.get("state") not in states
            or response.get("name", "gitstore-isolated-" + request["owner"]) !=
            "gitstore-isolated-" + request["owner"]
            or response.get("qualification", False) is not False
            or response.get("failureStage", "source-verification") not in stages
            or response.get("failureKind", "refused") not in
            ("permission", "refused", "timeout", "os-error", "unexpected")
            or response.get("capabilitiesDiscoveryTest", "running") not in ("running", "passed", "failed")
            or type(response.get("gitReady", False)) is not bool
            or type(response.get("liveProcesses", 0)) is not int
            or not 0 <= response.get("liveProcesses", 0) <= 4
            or not isinstance(processes, list) or len(processes) > 4
            or any(not isinstance(item, dict) or set(item) != {"pid", "executable", "state"}
                   or type(item["pid"]) is not int or item["pid"] < 1
                   or item["executable"] not in ("api", "git", "python")
                   or item["state"] not in ("live", "exited", "unverified") for item in processes)):
        raise base.Refused("invalid runtime control response")
    fields = ("owner", "state", "name", "qualification", "processes", "liveProcesses", "gitReady",
              "failureStage", "failureKind", "capabilitiesDiscoveryTest")
    print(json.dumps({field: response[field] for field in fields if field in response}))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["seal", "runtime", "control", "capabilities-discovery"])
    parser.add_argument("--root", required=True)
    parser.add_argument("--artifacts")
    args = parser.parse_args()
    root = Path(args.root)
    if args.action == "seal":
        seal(root, Path(args.artifacts))
    elif args.action == "runtime":
        runtime(root)
    elif args.action == "capabilities-discovery":
        root = base.checked_root(root)
        try:
            with base.locked(root) as record:
                if record.get("mode") != "linux-runner":
                    raise base.Refused("isolated integration requires a Linux runner")
                run_capabilities_discovery(root, record)
        except base.Refused as error:
            if str(error) == "capabilities integration failed; verify token grants and provider prerequisites":
                print("capabilities/discovery integration failed: token grants or provider prerequisites did not pass",
                      file=sys.stderr)
            elif str(error) == "capabilities integration could not start; verify fixture grants":
                print("capabilities/discovery integration refused: verify deployment gates and fixture grants",
                      file=sys.stderr)
            else:
                print("capabilities/discovery integration refused: verify private fixture prerequisites",
                      file=sys.stderr)
            sys.exit(2)
        print("capabilities/discovery integration passed")
    else:
        runtime_control(root)


if __name__ == "__main__":
    try:
        main()
    except PermissionError:
        print("isolated runtime permission denied", file=sys.stderr)
        sys.exit(2)
    except (base.Refused, OSError, ValueError, KeyError, subprocess.SubprocessError):
        print("isolated runtime refused; retain ownership receipts", file=sys.stderr)
        sys.exit(2)
