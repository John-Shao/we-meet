#!/usr/bin/env python3
"""Run the existing provider fixture verifier against a disposable local stack.

This file deliberately contains no second acceptance verifier.  It only refuses
unsafe invocation, owns the isolated infrastructure lifecycle, and invokes
work-e2e-provider for fixture success and timeout.  Child output is never echoed.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
import uuid
from dataclasses import dataclass
from urllib.parse import quote


REPO_ROOT = Path(__file__).resolve().parent.parent
COMPOSE_FILE = REPO_ROOT / "src" / "work" / "fixture" / "compose.yaml"
PROJECT_RE = re.compile(r"^work-provider-fixture-[0-9a-f]{12}$")
IMAGE_RE = re.compile(r"^work-provider-fixture:[0-9a-f]{12}$")
UUID_RE = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")
STATE_RE = re.compile(r"^[a-z][a-z0-9_]{0,63}$")
EVIDENCE_KEYS = {
    "mode",
    "provider",
    "fault",
    "org",
    "actor",
    "model",
    "region",
    "run_id",
    "task_id",
    "operation_id",
    "provider_hits",
    "run_state",
    "operation_state",
    "receipt_count",
    "usage_fact_count",
    "artifact_count",
    "artifact_version_count",
    "reconciled",
}
STRING_EVIDENCE_KEYS = EVIDENCE_KEYS - {
    "provider_hits",
    "receipt_count",
    "usage_fact_count",
    "artifact_count",
    "artifact_version_count",
    "reconciled",
}
BUILD_TIMEOUT_SECONDS = 30 * 60
STACK_TIMEOUT_SECONDS = 10 * 60
WORKER_READY_TIMEOUT_SECONDS = 3 * 60
RUNNER_TIMEOUT_SECONDS = 12 * 60
CLEANUP_TIMEOUT_SECONDS = 3 * 60


class FixtureError(Exception):
    """A fixed, non-sensitive failure code."""

    def __init__(self, code: str):
        super().__init__(code)
        self.code = code


class FixtureSignal(Exception):
    pass


class SafeArgumentParser(argparse.ArgumentParser):
    def error(self, message: str) -> None:
        # argparse's default error quotes the offending argument.  Never do that.
        raise FixtureError("invalid_arguments")


def parse_cli(args: list[str]) -> argparse.Namespace:
    parser = SafeArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument(
        "--local-fixture",
        action="store_true",
        help="run only fixture success and timeout on a disposable local Docker stack",
    )
    parser.add_argument(
        "--self-test",
        action="store_true",
        help="run Docker-free unit tests for this orchestrator",
    )
    parsed = parser.parse_args(args)
    if not parsed.local_fixture and not parsed.self_test:
        raise FixtureError("local_fixture_required")
    return parsed


def normalized_environment(environment: dict[str, str]) -> dict[str, str]:
    return {name.upper(): value for name, value in environment.items()}


def validate_environment(environment: dict[str, str]) -> None:
    """Reject ambient values that could redirect or authorize this fixture run."""

    env = normalized_environment(environment)
    if "DOCKER_HOST" in env:
        raise FixtureError("ambient_docker_host_forbidden")
    if "DOCKER_CONTEXT" in env:
        raise FixtureError("ambient_docker_context_forbidden")
    if "H02_ALLOW_PRODUCTION_SECRET" in env:
        raise FixtureError("production_secret_flag_forbidden")
    if "WORK_DATABASE_URL" in env:
        raise FixtureError("ambient_work_database_url_forbidden")
    if any(name.startswith("WORK_TEMPORAL_") for name in env):
        raise FixtureError("ambient_temporal_configuration_forbidden")

    provider_names = {
        "DASHSCOPE_API_KEY",
        "VOLCENGINE_API_KEY",
        "ARK_API_KEY",
        "DEEPSEEK_API_KEY",
        "OPENAI_API_KEY",
        "ANTHROPIC_API_KEY",
        "AZURE_OPENAI_API_KEY",
        "GOOGLE_API_KEY",
        "GEMINI_API_KEY",
        "OPENROUTER_API_KEY",
        "ALIBABA_CLOUD_ACCESS_KEY_ID",
        "ALIBABA_CLOUD_ACCESS_KEY_SECRET",
        "AWS_ACCESS_KEY_ID",
        "AWS_SECRET_ACCESS_KEY",
        "AWS_SESSION_TOKEN",
    }
    credential_markers = (
        "API_KEY",
        "APIKEY",
        "ACCESS_KEY",
        "ACCESSKEY",
        "PROVIDER_SECRET",
    )
    if any(
        name in provider_names or any(marker in name for marker in credential_markers)
        for name in env
    ):
        raise FixtureError("ambient_provider_credential_forbidden")

    fixture_owned = {
        "WORK_CONTENT_MASTER_KEY",
        "WORK_CONTENT_DIR",
        "WORK_RUNTIME_VERSION",
        "WORK_E2E_BIN_DIR",
        "WORK_E2E_SECRET_FILE",
        "WORK_E2E_ALLOW_REAL",
        "WORK_EGRESS_ALLOW_INSECURE_LOOPBACK_TLS",
        "WORK_HOST_BASE_URL",
        "WORK_HOST_CLIENT_CERT",
        "WORK_HOST_CLIENT_KEY",
        "WORK_HOST_CA",
        "WORK_ADVANCE_URL",
        "WORK_ADVANCE_CERT",
        "WORK_ADVANCE_KEY",
        "WORK_ADVANCE_CA",
        "WORK_AUTHZ_URL",
        "WORK_EGRESS_URL",
        "WORK_CONTENT_PROXY_URL",
    }
    if any(name in fixture_owned for name in env):
        raise FixtureError("ambient_fixture_configuration_forbidden")


def clean_subprocess_environment() -> dict[str, str]:
    """Pass only OS plumbing; never inherit Work/provider/proxy credentials."""

    allowed = {
        "PATH",
        "PATHEXT",
        "SYSTEMROOT",
        "WINDIR",
        "COMSPEC",
        "SYSTEMDRIVE",
        "TEMP",
        "TMP",
        "HOME",
        "USERPROFILE",
        "LANG",
        "LC_ALL",
        "APPDATA",
        "LOCALAPPDATA",
        "PROGRAMDATA",
        "PROGRAMFILES",
        "PROGRAMFILES(X86)",
        "PROGRAMW6432",
        "HOMEDRIVE",
        "HOMEPATH",
    }
    source = normalized_environment(os.environ)
    return {name: source[name] for name in allowed if name in source}


def local_docker_endpoint(endpoint: str) -> bool:
    value = endpoint.strip()
    if value.startswith("unix://"):
        return bool(value[len("unix://") :])
    if value.startswith("npipe://"):
        pipe = value[len("npipe://") :].replace("\\", "/").lstrip("/")
        return pipe.startswith("./pipe/docker") and "/" not in pipe[len("./pipe/") :]
    return False


def validate_docker_context() -> str:
    env = clean_subprocess_environment()
    try:
        context = (
            run_command(
                ["docker", "context", "show"],
                env=env,
                timeout=30,
                capture=True,
                failure_code="docker_context_unavailable",
            )
            .decode("utf-8", errors="strict")
            .strip()
        )
        if not re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", context):
            raise FixtureError("docker_context_unavailable")
        endpoint = (
            run_command(
                [
                    "docker",
                    "context",
                    "inspect",
                    context,
                    "--format",
                    "{{.Endpoints.docker.Host}}",
                ],
                env=env,
                timeout=30,
                capture=True,
                failure_code="docker_context_unavailable",
            )
            .decode("utf-8", errors="strict")
            .strip()
        )
    except (UnicodeError, FixtureError):
        raise FixtureError("docker_context_unavailable") from None
    if not local_docker_endpoint(endpoint):
        raise FixtureError("remote_docker_context_forbidden")
    run_command(
        ["docker", "compose", "version"],
        env=env,
        timeout=30,
        failure_code="docker_compose_unavailable",
    )
    return context


def run_command(
    args: list[str],
    *,
    env: dict[str, str],
    timeout: int,
    input_bytes: bytes | None = None,
    capture: bool = False,
    check: bool = True,
    failure_code: str = "command_failed",
) -> bytes:
    """Run a child without ever forwarding its stdout/stderr to the terminal."""

    try:
        process = subprocess.Popen(
            args,
            stdin=subprocess.PIPE if input_bytes is not None else subprocess.DEVNULL,
            stdout=subprocess.PIPE if capture else subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            env=env,
        )
    except OSError:
        raise FixtureError(failure_code) from None
    try:
        stdout, _ = process.communicate(input=input_bytes, timeout=timeout)
    except subprocess.TimeoutExpired:
        terminate_process(process)
        raise FixtureError(failure_code) from None
    except BaseException:
        terminate_process(process)
        raise
    if check and process.returncode != 0:
        raise FixtureError(failure_code)
    return stdout or b""


def terminate_process(process: subprocess.Popen[bytes]) -> None:
    try:
        process.terminate()
        process.wait(timeout=10)
    except (OSError, subprocess.TimeoutExpired):
        try:
            process.kill()
            process.wait(timeout=10)
        except (OSError, subprocess.TimeoutExpired):
            pass


def compose_command(
    project: str,
    env_file: Path,
    *arguments: str,
) -> list[str]:
    if not PROJECT_RE.fullmatch(project):
        raise FixtureError("invalid_project_name")
    return [
        "docker",
        "compose",
        "--env-file",
        str(env_file),
        "-p",
        project,
        "-f",
        str(COMPOSE_FILE),
        *arguments,
    ]


def compose_down_command(project: str, env_file: Path) -> list[str]:
    return compose_command(project, env_file, "down", "--volumes", "--remove-orphans")


def openssl(args: list[str], *, env: dict[str, str], capture: bool = False) -> bytes:
    return run_command(
        ["openssl", *args],
        env=env,
        timeout=60,
        capture=capture,
        failure_code="pki_generation_failed",
    )


def issue_certificate(
    root: Path,
    directory: Path,
    name: str,
    common_name: str,
    kind: str,
    san: str | None,
    env: dict[str, str],
) -> tuple[Path, Path]:
    directory.mkdir(parents=True, exist_ok=True)
    key_path = directory / f"{name}.key"
    cert_path = directory / f"{name}.crt"
    csr_path = root / f"{name}.csr"
    config_path = root / f"{name}.cnf"
    lines = [
        "[req]",
        "prompt = no",
        "distinguished_name = dn",
        "[dn]",
        f"CN = {common_name}",
        "[leaf]",
        "basicConstraints = critical,CA:FALSE",
        "keyUsage = critical,digitalSignature,keyEncipherment",
        f"extendedKeyUsage = {kind}",
    ]
    if san:
        lines.append(f"subjectAltName = {san}")
    config_path.write_text("\n".join(lines) + "\n", encoding="ascii")
    openssl(
        [
            "ecparam",
            "-name",
            "prime256v1",
            "-genkey",
            "-noout",
            "-out",
            str(key_path),
        ],
        env=env,
    )
    openssl(
        [
            "req",
            "-new",
            "-sha256",
            "-key",
            str(key_path),
            "-subj",
            f"/CN={common_name}",
            "-config",
            str(config_path),
            "-out",
            str(csr_path),
        ],
        env=env,
    )
    openssl(
        [
            "x509",
            "-req",
            "-sha256",
            "-days",
            "2",
            "-in",
            str(csr_path),
            "-CA",
            str(root / "ca.crt"),
            "-CAkey",
            str(root / "ca.key"),
            "-CAcreateserial",
            "-extfile",
            str(config_path),
            "-extensions",
            "leaf",
            "-out",
            str(cert_path),
        ],
        env=env,
    )
    return cert_path, key_path


def certificate_fingerprint(cert_path: Path, env: dict[str, str]) -> str:
    der = openssl(
        [
            "x509",
            "-in",
            str(cert_path),
            "-outform",
            "DER",
        ],
        env=env,
        capture=True,
    )
    return hashlib.sha256(der).hexdigest()


def generate_pki(root: Path, env: dict[str, str]) -> None:
    if shutil.which("openssl", path=env.get("PATH")) is None:
        raise FixtureError("openssl_unavailable")
    pki = root / "pki"
    ca_dir = pki / "ca"
    ca_dir.mkdir(parents=True)
    ca_config = root / "ca.cnf"
    ca_config.write_text(
        "[req]\nprompt = no\ndistinguished_name = dn\n"
        "[dn]\nCN = work-provider-fixture-ca\n[v3_ca]\n"
        "basicConstraints = critical,CA:TRUE\n"
        "keyUsage = critical,keyCertSign,cRLSign\n"
        "subjectKeyIdentifier = hash\n",
        encoding="ascii",
    )
    openssl(
        [
            "ecparam",
            "-name",
            "prime256v1",
            "-genkey",
            "-noout",
            "-out",
            str(root / "ca.key"),
        ],
        env=env,
    )
    openssl(
        [
            "req",
            "-new",
            "-x509",
            "-sha256",
            "-days",
            "2",
            "-key",
            str(root / "ca.key"),
            "-config",
            str(ca_config),
            "-extensions",
            "v3_ca",
            "-out",
            str(root / "ca.crt"),
        ],
        env=env,
    )
    shutil.copy2(root / "ca.crt", ca_dir / "ca.crt")

    server_specs = [
        ("authz", "authz", "DNS:work-authz,IP:127.0.0.1"),
        ("content", "content-proxy", "DNS:work-content-proxy,IP:127.0.0.1"),
        ("egress", "egress", "DNS:work-egress,IP:127.0.0.1"),
        ("runtime", "runtime", "DNS:work-runtime,IP:127.0.0.1"),
        ("temporal", "temporal-server", "DNS:temporal-server,IP:127.0.0.1"),
    ]
    for directory, name, san in server_specs:
        usage = "serverAuth,clientAuth" if name == "temporal-server" else "serverAuth"
        issue_certificate(root, pki / directory, name, name, usage, san, env)

    parent_cert, _ = issue_certificate(
        root, pki / "runtime", "parent", "work-parent", "clientAuth", None, env
    )
    egress_cert, _ = issue_certificate(
        root,
        pki / "egress",
        "egress-client",
        "work-egress-client",
        "clientAuth",
        None,
        env,
    )
    issue_certificate(
        root,
        pki / "worker",
        "worker-client",
        "work-go-worker",
        "clientAuth",
        None,
        env,
    )
    temporal_cert, temporal_key = issue_certificate(
        root,
        pki / "shared",
        "temporal-client",
        "work-temporal-client",
        "clientAuth",
        None,
        env,
    )

    for directory in ("runner", "relay", "worker", "temporal"):
        target = pki / directory
        target.mkdir(parents=True, exist_ok=True)
        shutil.copy2(temporal_cert, target / temporal_cert.name)
        shutil.copy2(temporal_key, target / temporal_key.name)
    api_dir = pki / "api"
    api_dir.mkdir(parents=True, exist_ok=True)
    shutil.copy2(parent_cert, api_dir / parent_cert.name)
    shutil.copy2(parent_cert.with_suffix(".key"), api_dir / "parent.key")

    registry = {
        "workloads": [
            {
                "fingerprint": certificate_fingerprint(parent_cert, env),
                "kind": "runtime_parent",
                "workload_id": "fixture-parent-1",
            },
            {
                "fingerprint": certificate_fingerprint(egress_cert, env),
                "kind": "egress",
                "workload_id": "fixture-egress-1",
            },
        ]
    }
    (pki / "authz" / "workloads.json").write_text(
        json.dumps(registry, separators=(",", ":")) + "\n", encoding="ascii"
    )

    # The CA private key and CSRs/configs are issuance-only material.  They are
    # removed before any container can mount the fixture PKI.
    for name in ("ca.key", "ca.crt", "ca.srl"):
        (root / name).unlink(missing_ok=True)
    for path in pki.iterdir():
        if path.is_file():
            path.unlink()
    for path in root.glob("*.cnf"):
        path.unlink()
    for path in root.glob("*.csr"):
        path.unlink()
    for path in pki.rglob("*"):
        if path.is_file():
            path.chmod(0o644)


def database_url(user: str, password: str, database: str) -> str:
    return (
        f"postgresql://{quote(user, safe='')}:{quote(password, safe='')}"
        f"@postgres:5432/{database}?sslmode=disable"
    )


def write_fixture_configuration(root: Path, project: str, image: str) -> Path:
    admin_password = secrets.token_urlsafe(32)
    app_password = secrets.token_urlsafe(32)
    migrator_password = secrets.token_urlsafe(32)
    temporal_password = secrets.token_urlsafe(32)
    values = {
        "FIXTURE_ROOT": str(root).replace("\\", "/"),
        "FIXTURE_ENV_FILE": str(root / "fixture.env").replace("\\", "/"),
        "FIXTURE_IMAGE": image,
        "POSTGRES_ADMIN_PASSWORD": admin_password,
        "POSTGRES_APP_PASSWORD": app_password,
        "POSTGRES_MIGRATOR_PASSWORD": migrator_password,
        "POSTGRES_TEMPORAL_PASSWORD": temporal_password,
        "WORK_DATABASE_URL": database_url("work_fixture_login", app_password, "work"),
        "WORK_MIGRATOR_DATABASE_URL": database_url(
            "work_migrator_login", migrator_password, "work"
        ),
        "WORK_CONTENT_MASTER_KEY": secrets.token_hex(32),
        "WORK_CSRF_SECRET": secrets.token_hex(32),
        "WORK_RUNTIME_VERSION": f"provider-fixture-{project.rsplit('-', 1)[1]}",
    }
    env_path = root / "fixture.env"
    env_path.write_text(
        "".join(f"{name}={value}\n" for name, value in values.items()),
        encoding="ascii",
    )
    env_path.chmod(0o600)
    return env_path


def write_database_init(root: Path) -> None:
    init_dir = root / "initdb"
    init_dir.mkdir()
    roles = """
DO $$
DECLARE role_name text;
BEGIN
  FOREACH role_name IN ARRAY ARRAY[
    'work_owner','work_api','work_worker','work_ledger','work_migrator',
    'work_ops','work_directory','work_governance_events','work_operator'
  ] LOOP
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = role_name) THEN
      EXECUTE format('CREATE ROLE %I NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS', role_name);
    END IF;
  END LOOP;
END $$;
""".lstrip()
    (init_dir / "01-roles.sql").write_text(roles, encoding="ascii")

    values = {}
    for line in (root / "fixture.env").read_text(encoding="ascii").splitlines():
        name, value = line.split("=", 1)
        values[name] = value
    app_password = values["POSTGRES_APP_PASSWORD"]
    migrator_password = values["POSTGRES_MIGRATOR_PASSWORD"]
    temporal_password = values["POSTGRES_TEMPORAL_PASSWORD"]
    if not all(
        re.fullmatch(r"[A-Za-z0-9_-]{43}", value)
        for value in (app_password, migrator_password, temporal_password)
    ):
        raise FixtureError("configuration_generation_failed")
    databases = f"""
CREATE ROLE work_fixture_login LOGIN PASSWORD '{app_password}'
  NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT;
GRANT work_api, work_worker TO work_fixture_login;
CREATE ROLE work_migrator_login LOGIN PASSWORD '{migrator_password}'
  NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT;
GRANT work_owner TO work_migrator_login;
CREATE ROLE temporal_fixture LOGIN PASSWORD '{temporal_password}'
  NOSUPERUSER NOCREATEDB NOCREATEROLE INHERIT;
CREATE DATABASE work OWNER work_owner;
CREATE DATABASE temporal OWNER temporal_fixture;
CREATE DATABASE temporal_visibility OWNER temporal_fixture;
""".lstrip()
    (init_dir / "02-databases.sql").write_text(databases, encoding="ascii")
    for path in init_dir.iterdir():
        path.chmod(0o644)


def run_database_sql(
    project: str,
    env_file: Path,
    env: dict[str, str],
    sql: str,
    *,
    failure_code: str,
    org: str = "",
    actor: str = "",
) -> None:
    command = compose_command(
        project,
        env_file,
        "exec",
        "-T",
        "postgres",
        "sh",
        "-c",
        'PGPASSWORD="$POSTGRES_PASSWORD" psql -h 127.0.0.1 '
        '-U "$POSTGRES_USER" -d work -X -v ON_ERROR_STOP=1 '
        '-v org="$1" -v actor="$2"',
        "sh",
        org,
        actor,
    )
    run_command(
        command,
        env=env,
        input_bytes=sql.encode("utf-8"),
        timeout=60,
        failure_code=failure_code,
    )


def grant_usage_fact_read(
    project: str,
    env_file: Path,
    env: dict[str, str],
) -> None:
    run_database_sql(
        project,
        env_file,
        env,
        "SET ROLE work_owner; GRANT SELECT ON work.operation_usage_fact, work.usage_daily TO work_worker;\n",
        failure_code="usage_grant_failed",
    )


def seed_organization(
    project: str,
    env_file: Path,
    env: dict[str, str],
    fault: str,
) -> tuple[str, str]:
    org = f"fixture_{fault.replace('-', '_')}_{secrets.token_hex(8)}"
    actor = str(uuid.uuid4())
    sql = """
BEGIN;
SET LOCAL ROLE work_owner;
SELECT set_config('app.org_id', :'org', true);
INSERT INTO work.org
  (id, status, home_region, name, execution_enabled, operator_suspended)
VALUES
  (:'org', 'active', 'cn-beijing', 'Provider fixture ' || :'org', true, false);
UPDATE work.org_policy SET allow_auto_readonly = true WHERE org_id = :'org';
INSERT INTO work.member (org_id, subject_id, status, role, work_seat)
VALUES (:'org', :'actor', 'active', 'owner', true);
COMMIT;
""".lstrip()
    run_database_sql(
        project,
        env_file,
        env,
        sql,
        failure_code="organization_seed_failed",
        org=org,
        actor=actor,
    )
    return org, actor


def temporal_worker_ready(
    project: str,
    env_file: Path,
    env: dict[str, str],
) -> bool:
    command = compose_command(
        project,
        env_file,
        "exec",
        "-T",
        "temporal",
        "temporal",
        "task-queue",
        "describe",
        "--address",
        "temporal-server:7233",
        "--namespace",
        "default",
        "--task-queue",
        "fixture-run",
        "--tls",
        "--tls-ca-path",
        "/fixture/ca/ca.crt",
        "--tls-cert-path",
        "/fixture/pki/temporal-client.crt",
        "--tls-key-path",
        "/fixture/pki/temporal-client.key",
        "--tls-server-name",
        "temporal-server",
        "--output",
        "json",
    )
    try:
        output = run_command(
            command,
            env=env,
            timeout=15,
            capture=True,
            failure_code="worker_not_ready",
        )
        document = json.loads(output.decode("utf-8", errors="strict"))
    except (FixtureError, UnicodeError, json.JSONDecodeError):
        return False

    def contains_poller(value: object) -> bool:
        if isinstance(value, dict):
            for key, child in value.items():
                if key.lower() == "pollers" and isinstance(child, list) and child:
                    return True
                if contains_poller(child):
                    return True
        elif isinstance(value, list):
            return any(contains_poller(child) for child in value)
        return False

    return contains_poller(document)


def wait_for_worker(
    project: str,
    env_file: Path,
    env: dict[str, str],
) -> None:
    deadline = time.monotonic() + WORKER_READY_TIMEOUT_SECONDS
    while True:
        if temporal_worker_ready(project, env_file, env):
            return
        if time.monotonic() >= deadline:
            raise FixtureError("worker_not_ready")
        time.sleep(1)


def parse_evidence(
    output: bytes,
    *,
    fault: str,
    provider: str,
    region: str,
    org: str,
    actor: str,
) -> dict[str, object]:
    if len(output) > 1 << 20:
        raise FixtureError("runner_evidence_invalid")
    try:
        value = json.loads(output.decode("utf-8", errors="strict"))
    except (UnicodeError, json.JSONDecodeError):
        raise FixtureError("runner_evidence_invalid") from None
    if not isinstance(value, dict) or set(value) != EVIDENCE_KEYS:
        raise FixtureError("runner_evidence_invalid")
    if any(
        not isinstance(value[key], str) or not value[key]
        for key in STRING_EVIDENCE_KEYS
    ):
        raise FixtureError("runner_evidence_invalid")
    for key in (
        "provider_hits",
        "receipt_count",
        "usage_fact_count",
        "artifact_count",
        "artifact_version_count",
    ):
        if type(value[key]) is not int or value[key] < 0:
            raise FixtureError("runner_evidence_invalid")
    if type(value["reconciled"]) is not bool:
        raise FixtureError("runner_evidence_invalid")
    expected = {
        "mode": "fixture",
        "fault": fault,
        "provider": provider,
        "region": region,
        "model": "fixture-model",
        "org": org,
        "actor": actor,
    }
    if any(value[key] != expected_value for key, expected_value in expected.items()):
        raise FixtureError("runner_evidence_invalid")
    if any(
        not UUID_RE.fullmatch(value[key])
        for key in ("run_id", "task_id", "operation_id")
    ):
        raise FixtureError("runner_evidence_invalid")
    if any(
        not STATE_RE.fullmatch(value[key]) for key in ("run_state", "operation_state")
    ):
        raise FixtureError("runner_evidence_invalid")
    if value["provider_hits"] != 1:
        raise FixtureError("runner_evidence_invalid")
    return value


def metric_total(output: bytes, name: str) -> int:
    if len(output) > 1 << 20:
        raise FixtureError("egress_metrics_invalid")
    try:
        text = output.decode("utf-8", errors="strict")
    except UnicodeError:
        raise FixtureError("egress_metrics_invalid") from None
    pattern = re.compile(rf"^{re.escape(name)}\{{[^}}]*\}} ([0-9]+)$", re.MULTILINE)
    return sum(int(match.group(1)) for match in pattern.finditer(text))


def read_egress_metric_totals(
    project: str,
    env_file: Path,
    env: dict[str, str],
) -> dict[str, int]:
    output = run_command(
        compose_command(
            project,
            env_file,
            "exec",
            "-T",
            "egress",
            "curl",
            "--fail",
            "--silent",
            "--max-time",
            "5",
            "http://127.0.0.1:19095/metrics",
        ),
        env=env,
        timeout=30,
        capture=True,
        failure_code="egress_metrics_unavailable",
    )
    return {
        "work_provider_requests_total": metric_total(
            output, "work_provider_requests_total"
        ),
        "work_model_ttft_seconds_count": metric_total(
            output, "work_model_ttft_seconds_count"
        ),
    }


def verify_metric_delta(
    before: dict[str, int],
    after: dict[str, int],
    name: str,
    expected: int,
) -> None:
    if after.get(name, 0) - before.get(name, 0) != expected:
        raise FixtureError("egress_metrics_mismatch")


def read_relay_outbox_lag_count(
    project: str,
    env_file: Path,
    env: dict[str, str],
) -> int:
    output = run_command(
        compose_command(
            project,
            env_file,
            "exec",
            "-T",
            "relay",
            "curl",
            "--fail",
            "--silent",
            "--max-time",
            "5",
            "http://127.0.0.1:19091/metrics",
        ),
        env=env,
        timeout=30,
        capture=True,
        failure_code="relay_metrics_unavailable",
    )
    return metric_total(output, "work_outbox_lag_seconds_count")


def metric_delta(before: int, after: int, name: str) -> int:
    delta = after - before
    if delta < 0:
        raise FixtureError("metrics_counter_decreased")
    return delta


def wait_for_outbox_lag_increase(
    project: str,
    env_file: Path,
    env: dict[str, str],
    before: int,
) -> tuple[int, int]:
    deadline = time.monotonic() + 10
    while True:
        after = read_relay_outbox_lag_count(project, env_file, env)
        delta = metric_delta(before, after, "work_outbox_lag_seconds_count")
        if delta >= 1:
            return after, delta
        if time.monotonic() >= deadline:
            raise FixtureError("outbox_lag_sample_missing")
        time.sleep(0.25)


def run_fixture_leg(
    project: str,
    env_file: Path,
    env: dict[str, str],
    fault: str,
) -> dict[str, object]:
    provider = "deepseek" if fault == "success" else "aliyun"
    region = "global" if fault == "success" else "cn-beijing"
    org, actor = seed_organization(project, env_file, env, fault)
    command = compose_command(
        project,
        env_file,
        "exec",
        "-T",
        "runner",
        "/usr/local/bin/work-e2e-provider",
        "-mode",
        "fixture",
        "-provider",
        provider,
        "-fault",
        fault,
        "-org",
        org,
        "-actor",
        actor,
        "-model",
        "fixture-model",
        "-region",
        region,
        "-timeout",
        "10m",
    )
    output = run_command(
        command,
        env=env,
        timeout=RUNNER_TIMEOUT_SECONDS,
        capture=True,
        failure_code=f"fixture_{fault.replace('-', '_')}_failed",
    )
    evidence = parse_evidence(
        output, fault=fault, provider=provider, region=region, org=org, actor=actor
    )
    print(
        f"fixture {fault}: PASS; provider_hits={evidence['provider_hits']}; "
        f"run_state={evidence['run_state']}; operation_state={evidence['operation_state']}; "
        f"receipt_count={evidence['receipt_count']}; usage_fact_count={evidence['usage_fact_count']}; "
        f"artifact_count={evidence['artifact_count']}; "
        f"artifact_version_count={evidence['artifact_version_count']}",
        flush=True,
    )
    return evidence


@dataclass
class StackResources:
    project: str
    image: str
    env_file: Path
    compose_attempted: bool = False
    image_built: bool = False


def cleanup_stack(resources: StackResources, env: dict[str, str]) -> bool:
    ok = True
    if resources.compose_attempted:
        try:
            run_command(
                compose_down_command(resources.project, resources.env_file),
                env=env,
                timeout=CLEANUP_TIMEOUT_SECONDS,
                failure_code="compose_down_failed",
            )
        except FixtureError:
            ok = False
    if resources.image_built:
        try:
            images = run_command(
                [
                    "docker",
                    "image",
                    "ls",
                    "--filter",
                    f"reference={resources.image}",
                    "--format",
                    "{{.Repository}}:{{.Tag}}",
                ],
                env=env,
                timeout=60,
                capture=True,
                failure_code="image_inspect_failed",
            )
            if resources.image in images.decode("utf-8", errors="strict").splitlines():
                run_command(
                    ["docker", "image", "rm", resources.image],
                    env=env,
                    timeout=120,
                    failure_code="image_cleanup_failed",
                )
        except (FixtureError, UnicodeError):
            ok = False
    return ok


def orchestrate(
    root: Path,
    resources: StackResources,
    env: dict[str, str],
) -> None:
    generate_pki(root, env)
    env_file = write_fixture_configuration(root, resources.project, resources.image)
    resources.env_file = env_file
    write_database_init(root)

    print("Building the disposable fixture image...", flush=True)
    resources.compose_attempted = True
    resources.image_built = True
    run_command(
        compose_command(resources.project, env_file, "build"),
        env=env,
        timeout=BUILD_TIMEOUT_SECONDS,
        failure_code="image_build_failed",
    )
    if not IMAGE_RE.fullmatch(resources.image):
        raise FixtureError("invalid_image_name")

    print("Starting fresh PostgreSQL, Temporal, and Work services...", flush=True)
    run_command(
        compose_command(
            resources.project,
            env_file,
            "up",
            "--detach",
            "--no-build",
            "--wait",
            "--wait-timeout",
            str(STACK_TIMEOUT_SECONDS),
        ),
        env=env,
        timeout=STACK_TIMEOUT_SECONDS + 120,
        failure_code="stack_readiness_failed",
    )
    print("Applying the fixture-only usage read grant...", flush=True)
    grant_usage_fact_read(resources.project, env_file, env)
    print("Waiting for the authenticated Temporal worker poller...", flush=True)
    wait_for_worker(resources.project, env_file, env)
    before = read_egress_metric_totals(resources.project, env_file, env)
    relay_before = read_relay_outbox_lag_count(resources.project, env_file, env)
    run_fixture_leg(resources.project, env_file, env, "success")
    after = read_egress_metric_totals(resources.project, env_file, env)
    verify_metric_delta(before, after, "work_provider_requests_total", 1)
    verify_metric_delta(before, after, "work_model_ttft_seconds_count", 1)
    relay_after, outbox_delta = wait_for_outbox_lag_increase(
        resources.project, env_file, env, relay_before
    )
    print(
        "fixture success metrics: PASS; request_delta=1; ttft_delta=1; "
        f"outbox_lag_delta={outbox_delta}",
        flush=True,
    )

    before = after
    relay_before = relay_after
    run_fixture_leg(resources.project, env_file, env, "timeout")
    after = read_egress_metric_totals(resources.project, env_file, env)
    verify_metric_delta(before, after, "work_provider_requests_total", 1)
    verify_metric_delta(before, after, "work_model_ttft_seconds_count", 0)
    relay_after = read_relay_outbox_lag_count(resources.project, env_file, env)
    outbox_delta = metric_delta(relay_before, relay_after, "work_outbox_lag_seconds_count")
    print(
        "fixture timeout metrics: PASS; request_delta=1; ttft_delta=0; "
        f"outbox_lag_delta={outbox_delta}",
        flush=True,
    )


def run_local_fixture(docker_context: str) -> None:
    env = clean_subprocess_environment()
    env["DOCKER_CONTEXT"] = docker_context
    suffix = secrets.token_hex(6)
    project = f"work-provider-fixture-{suffix}"
    image = f"work-provider-fixture:{suffix}"
    root = Path(tempfile.mkdtemp(prefix="work-provider-fixture-")).resolve()
    resources = StackResources(
        project=project, image=image, env_file=root / "fixture.env"
    )
    failure: BaseException | None = None
    cleanup_ok = True
    old_handlers: dict[int, object] = {}
    try:
        orchestrate(root, resources, env)
    except BaseException as exc:
        failure = exc
    finally:
        # A second interrupt must not abandon compose down or temp removal.
        for signum in (signal.SIGINT, signal.SIGTERM):
            old_handlers[signum] = signal.getsignal(signum)
            signal.signal(signum, signal.SIG_IGN)
        try:
            cleanup_ok = cleanup_stack(resources, env)
        except BaseException:
            cleanup_ok = False
        try:
            shutil.rmtree(root)
        except OSError:
            cleanup_ok = False
        finally:
            for signum, handler in old_handlers.items():
                signal.signal(signum, handler)
    if not cleanup_ok:
        raise FixtureError("cleanup_failed")
    if failure is not None:
        raise failure
    print("Cleanup complete.", flush=True)


class OrchestratorUnitTests(unittest.TestCase):
    def test_local_fixture_flag_is_required(self) -> None:
        with self.assertRaises(FixtureError) as caught:
            parse_cli([])
        self.assertEqual(caught.exception.code, "local_fixture_required")

    def test_real_mode_and_other_verifier_flags_are_rejected(self) -> None:
        for args in (
            ["--local-fixture", "--real"],
            ["--local-fixture", "--mode", "real"],
            ["--local-fixture", "--fault", "receipt-loss"],
            ["--local-fixture", "unexpected"],
        ):
            with self.subTest(args=args), self.assertRaises(FixtureError) as caught:
                parse_cli(list(args))
            self.assertEqual(caught.exception.code, "invalid_arguments")

    def test_ambient_database_temporal_and_provider_values_are_rejected(self) -> None:
        cases = {
            "DOCKER_HOST": "tcp://remote.example:2375",
            "DOCKER_CONTEXT": "remote",
            "WORK_DATABASE_URL": "postgresql://private/secret",
            "WORK_TEMPORAL_ADDRESS": "private:7233",
            "OPENAI_API_KEY": "not-a-real-key",
            "DASHSCOPE_API_KEY": "not-a-real-key",
            "VOLC_ACCESSKEY": "not-a-real-key",
            "H02_ALLOW_PRODUCTION_SECRET": "1",
            "WORK_E2E_ALLOW_REAL": "1",
            "WORK_CONTENT_MASTER_KEY": "00",
        }
        for name, value in cases.items():
            with self.subTest(name=name), self.assertRaises(FixtureError):
                validate_environment({name: value})

    def test_clean_environment_is_accepted(self) -> None:
        validate_environment({"PATH": "/usr/bin", "LANG": "C.UTF-8"})

    def test_only_local_docker_endpoints_are_accepted(self) -> None:
        self.assertTrue(local_docker_endpoint("unix:///var/run/docker.sock"))
        self.assertTrue(
            local_docker_endpoint("npipe:////./pipe/dockerDesktopLinuxEngine")
        )
        self.assertFalse(local_docker_endpoint("tcp://127.0.0.1:2375"))
        self.assertFalse(local_docker_endpoint("ssh://remote.example"))
        self.assertFalse(local_docker_endpoint("npipe:////remote/pipe/docker_engine"))

    def test_compose_has_no_published_ports_or_external_networks(self) -> None:
        source = COMPOSE_FILE.read_text(encoding="utf-8")
        self.assertNotRegex(source, r"(?m)^\s*ports:")
        self.assertNotRegex(source, r"(?m)^\s*external:")
        self.assertRegex(source, r"(?m)^\s*internal:\s*true\s*$")

    def test_cleanup_command_has_required_volume_and_orphan_flags(self) -> None:
        command = compose_down_command(
            "work-provider-fixture-0123456789ab", Path("D:/tmp/fixture.env")
        )
        self.assertEqual(command[-3:], ["down", "--volumes", "--remove-orphans"])
        self.assertIn("work-provider-fixture-0123456789ab", command)
        self.assertIn(str(Path("D:/tmp/fixture.env")), command)

    def test_project_name_is_not_user_controlled(self) -> None:
        with self.assertRaises(FixtureError):
            compose_command("other-project", Path("fixture.env"), "down")
        with self.assertRaises(FixtureError):
            compose_command(
                "work-provider-fixture-../escape", Path("fixture.env"), "down"
            )

    def test_metric_totals_and_deltas_are_exact(self) -> None:
        output = b"""# TYPE work_provider_requests_total counter
work_provider_requests_total{http_status="200",org_id="org_a"} 1
work_provider_requests_total{http_status="504",org_id="org_b"} 2
# TYPE work_model_ttft_seconds histogram
work_model_ttft_seconds_count{org_id="org_a",provider="deepseek"} 1
"""
        self.assertEqual(metric_total(output, "work_provider_requests_total"), 3)
        self.assertEqual(metric_total(output, "work_model_ttft_seconds_count"), 1)
        self.assertEqual(metric_total(output, "missing_metric"), 0)
        before = {"work_provider_requests_total": 3, "work_model_ttft_seconds_count": 1}
        after = {"work_provider_requests_total": 4, "work_model_ttft_seconds_count": 1}
        verify_metric_delta(before, after, "work_provider_requests_total", 1)
        verify_metric_delta(before, after, "work_model_ttft_seconds_count", 0)
        with self.assertRaises(FixtureError) as caught:
            verify_metric_delta(before, after, "work_model_ttft_seconds_count", 1)
        self.assertEqual(caught.exception.code, "egress_metrics_mismatch")
        self.assertEqual(metric_delta(1, 3, "work_outbox_lag_seconds_count"), 2)
        self.assertEqual(metric_delta(3, 3, "work_outbox_lag_seconds_count"), 0)
        with self.assertRaises(FixtureError) as caught:
            metric_delta(3, 2, "work_outbox_lag_seconds_count")
        self.assertEqual(caught.exception.code, "metrics_counter_decreased")

    def test_evidence_parser_accepts_only_the_runner_schema(self) -> None:
        evidence = {
            "mode": "fixture",
            "provider": "deepseek",
            "fault": "success",
            "org": "fixture_success_0123456789abcdef",
            "actor": "11111111-1111-4111-8111-111111111111",
            "model": "fixture-model",
            "region": "global",
            "run_id": "22222222-2222-4222-8222-222222222222",
            "task_id": "33333333-3333-4333-8333-333333333333",
            "operation_id": "44444444-4444-4444-8444-444444444444",
            "provider_hits": 1,
            "run_state": "succeeded",
            "operation_state": "succeeded",
            "receipt_count": 1,
            "usage_fact_count": 1,
            "artifact_count": 1,
            "artifact_version_count": 1,
            "reconciled": False,
        }
        parsed = parse_evidence(
            json.dumps(evidence).encode(),
            fault="success",
            provider="deepseek",
            region="global",
            org=evidence["org"],
            actor=evidence["actor"],
        )
        self.assertEqual(parsed, evidence)
        evidence["provider_body"] = "must not be printed"
        with self.assertRaises(FixtureError):
            parse_evidence(
                json.dumps(evidence).encode(),
                fault="success",
                provider="deepseek",
                region="global",
                org=evidence["org"],
                actor=evidence["actor"],
            )
        with self.assertRaises(FixtureError):
            parse_evidence(
                b"x" * ((1 << 20) + 1),
                fault="success",
                provider="deepseek",
                region="global",
                org=evidence["org"],
                actor=evidence["actor"],
            )


def main() -> int:
    try:
        options = parse_cli(sys.argv[1:])
    except FixtureError as exc:
        print(f"work-provider-fixture-e2e: {exc.code}", file=sys.stderr)
        return 2

    if options.self_test:
        suite = unittest.defaultTestLoader.loadTestsFromTestCase(OrchestratorUnitTests)
        result = unittest.TextTestRunner(verbosity=2).run(suite)
        return 0 if result.wasSuccessful() else 1

    def interrupted(signum: int, frame: object) -> None:
        raise FixtureSignal()

    signal.signal(signal.SIGINT, interrupted)
    signal.signal(signal.SIGTERM, interrupted)
    try:
        validate_environment(dict(os.environ))
        docker_context = validate_docker_context()
        print("Local Docker safety checks passed.", flush=True)
        run_local_fixture(docker_context)
        return 0
    except FixtureSignal:
        print("work-provider-fixture-e2e: interrupted", file=sys.stderr)
        return 130
    except KeyboardInterrupt:
        print("work-provider-fixture-e2e: interrupted", file=sys.stderr)
        return 130
    except FixtureError as exc:
        print(f"work-provider-fixture-e2e: {exc.code}", file=sys.stderr)
        return 1
    except Exception:
        print("work-provider-fixture-e2e: internal_failure", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
