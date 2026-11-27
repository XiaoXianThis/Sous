# Embedded by the workstation runner; execute with python3 -I from outside the install tree.
import ctypes
import fcntl
import json
import os
from pathlib import Path
import pwd
import selectors
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time


SIZE_RECORD = ".sous-binary-size"
MAX_PROBE_OUTPUT = 1024 * 1024


def binary_size(directory, entry):
    if directory.is_symlink() or not directory.is_dir():
        raise ValueError("助手安装目录无效")
    launcher = directory / entry
    if launcher.is_symlink() and os.path.isabs(os.readlink(launcher)):
        raise ValueError("助手启动路径不能随安装移动")
    binary = launcher.resolve(strict=True)
    info = binary.stat()
    if not binary.is_relative_to(directory.resolve()) or not stat.S_ISREG(info.st_mode) or not (info.st_mode & 0o111) or info.st_size <= 0:
        raise ValueError("助手主二进制无效")
    return info.st_size


def check_install(directory, cfg):
    size = binary_size(directory, cfg["Check"])
    fd = os.open(directory / SIZE_RECORD, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as saved:
        if not stat.S_ISREG(os.fstat(saved.fileno()).st_mode) or saved.read(32) != f"{size}\n".encode():
            raise ValueError("助手主二进制大小不符")
    check_version(directory, cfg)


def check_version(directory, cfg):
    modules = directory / "lib" / "node_modules"
    if cfg["Package"]:
        check_manifest(modules, cfg["Package"], cfg["Version"])
    if cfg["CLIPackage"]:
        codex_launcher(directory, cfg)


def codex_launcher(directory, cfg):
    modules = directory / "lib" / "node_modules"
    launcher = directory / "bin" / "codex"
    if not launcher.exists() and not launcher.is_symlink():
        # The already published helper image installed Codex as a nested npm
        # dependency. Accept it only if that image actually has today's pin.
        modules = modules / cfg["Package"] / "node_modules"
        launcher = modules / ".bin" / "codex"
    check_manifest(modules, cfg["CLIPackage"], cfg["CLIVersion"])
    binary_size(directory, str(launcher.relative_to(directory)))
    if launcher.resolve() != (modules / cfg["CLIPackage"] / "bin" / "codex.js").resolve(strict=True):
        raise ValueError("Codex 启动路径不符")
    return launcher


def check_manifest(modules, package, version):
    manifest = modules / package / "package.json"
    fd = os.open(manifest, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as saved:
        if not stat.S_ISREG(os.fstat(saved.fileno()).st_mode):
            raise ValueError("助手安装清单无效")
        contents = saved.read(1024 * 1024 + 1)
    if len(contents) > 1024 * 1024:
        raise ValueError("助手安装清单过大")
    metadata = json.loads(contents)
    if not isinstance(metadata, dict) or metadata.get("name") != package or metadata.get("version") != version:
        raise ValueError("助手安装版本不符")


def install_status(checks):
    installed, repair = [], []
    for check in checks:
        directory = Path(check["Dir"])
        if not check["Managed"]:
            if (directory / check["Check"]).exists():
                installed.append(check["ID"])
        elif directory.exists() or directory.is_symlink():
            try:
                check_install(directory, check)
                installed.append(check["ID"])
            except (OSError, ValueError, RuntimeError):
                repair.append(check["ID"])
    print(json.dumps({"installed": installed, "needs_reinstall": repair}))


def stop_group(proc):
    try:
        os.killpg(proc.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    except PermissionError:
        if sys.platform != "darwin":
            raise
        proc.kill()  # The local macOS test runner may disallow group signals.
    proc.wait()


def run_npm(stage, scratch, packages):
    home = scratch / "npm-home"
    home.mkdir(mode=0o700)
    env = {"PATH": os.environ["PATH"], "HOME": str(home), "CI": "1", "npm_config_update_notifier": "false"}
    cmd = ["npm", "install", "-g", "--no-fund", "--no-audit", "--loglevel=error", "--cache", str(home / "cache"), "--prefix", str(stage)]
    with subprocess.Popen(cmd + packages, cwd=scratch, env=env, stdin=subprocess.DEVNULL, start_new_session=True) as proc:
        try:
            if proc.wait(timeout=15 * 60) != 0:
                raise ValueError("npm 安装失败")
        except subprocess.TimeoutExpired as exc:
            raise ValueError("npm 安装超时") from exc
        finally:
            if proc.returncode is None:
                stop_group(proc)


def probe(stage, scratch, cfg):
    home, tools = scratch / "probe-home", scratch / "probe-bin"
    home.mkdir(mode=0o700)
    tools.mkdir(mode=0o755)
    # Only expose Node, so the probe must use the staged adapter and its
    # own dependencies instead of any globally installed CLI.
    if node := shutil.which("node"):
        (tools / "node").symlink_to(os.path.realpath(node))
    identity = {}
    if os.geteuid() == 0:
        user = pwd.getpwnam("nobody")
        os.chown(home, user.pw_uid, user.pw_gid)
        identity = {"user": user.pw_uid, "group": user.pw_gid, "extra_groups": []}
    env = dict(kv.split("=", 1) for kv in cfg["Env"] or [])
    env.update(HOME=str(home), TMPDIR=str(home), PATH=f"{stage / 'bin'}:{tools}:/usr/bin:/bin", LANG="C.UTF-8", CI="1")
    if cfg["CLIPackage"]:
        cli = codex_launcher(stage, cfg)
        version = subprocess.run([str(cli), "--version"], cwd=home, env=env, stdin=subprocess.DEVNULL,
                                 stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=cfg["Timeout"],
                                 check=True, **identity).stdout.strip()
        if version != f"codex-cli {cfg['CLIVersion']}".encode():
            raise ValueError("Codex CLI 版本不符")
        env["CODEX_PATH"] = str(cli)
    request = {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": 1, "clientCapabilities": {}, "clientInfo": {"name": "sous-install-probe", "version": "1"}}}
    argv = [str(stage / cfg["Check"])] + (cfg["Args"] or [])
    with subprocess.Popen(argv, cwd=home, env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, start_new_session=True, **identity) as proc:
        try:
            proc.stdin.write(json.dumps(request).encode() + b"\n")
            proc.stdin.flush()
            deadline = time.monotonic() + cfg["Timeout"]
            with selectors.DefaultSelector() as reads:
                reads.register(proc.stdout, selectors.EVENT_READ)
                total, pending = 0, b""
                while (remaining := deadline - time.monotonic()) > 0 and reads.select(remaining):
                    part = os.read(proc.stdout.fileno(), 8192)
                    total += len(part)
                    if not part or total > MAX_PROBE_OUTPUT:
                        raise ValueError("ACP initialize 未返回有效响应")
                    pending += part
                    while b"\n" in pending:
                        line, pending = pending.split(b"\n", 1)
                        response = json.loads(line.decode("utf-8"))
                        if not isinstance(response, dict) or response.get("jsonrpc") != "2.0":
                            raise ValueError("ACP initialize 响应无效")
                        if "id" not in response and "method" in response:
                            continue
                        result = response.get("result")
                        if type(response.get("id")) is int and response["id"] == 1 and "error" not in response and isinstance(result, dict) and type(result.get("protocolVersion")) is int and result["protocolVersion"] == 1:
                            return
                        raise ValueError("ACP initialize 响应无效")
            raise ValueError("ACP initialize 探测超时")
        finally:
            stop_group(proc)


def exchange(stage, final):
    # Replacing a nonempty directory needs an exchange; two ordinary renames
    # would leave a visible gap and could lose the original on interruption.
    libc = ctypes.CDLL(None, use_errno=True)
    src, dst = os.fsencode(stage), os.fsencode(final)
    if sys.platform == "linux":
        rc = libc.renameat2(-100, src, -100, dst, 2)  # AT_FDCWD, RENAME_EXCHANGE
    elif sys.platform == "darwin":
        rc = libc.renamex_np(src, dst, 2)  # RENAME_SWAP, for local installer tests
    else:
        raise ValueError("不支持原子替换助手安装")
    if rc != 0:
        raise OSError(os.strerror(ctypes.get_errno()))


def remove_stage(stage):
    if stage.is_symlink():
        stage.unlink()
    elif stage.exists():
        shutil.rmtree(stage)


def install(cfg):
    final = Path(cfg["Dir"])
    stage = final.with_name(final.name + ".new")
    final.parent.mkdir(parents=True, exist_ok=True)
    with (final.parent / ("." + final.name + ".install.lock")).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        remove_stage(stage)
        if cfg["Package"]:
            try:
                check_install(final, cfg)
            except (OSError, ValueError, RuntimeError):
                pass  # Missing or invalid: go through the normal staged install.
            else:
                return
        stage.mkdir(mode=0o755)
        try:
            with tempfile.TemporaryDirectory(prefix="sous-install-") as work:
                scratch = Path(work)
                scratch.chmod(0o755)
                run_npm(stage, scratch, cfg["Packages"])
                if os.geteuid() == 0:
                    subprocess.run(["chown", "-hR", "0:0", stage], check=True)
                subprocess.run(["chmod", "-R", "a+rX,go-w", stage], check=True)
                size = binary_size(stage, cfg["Check"])
                probe(stage, scratch, cfg)
                if binary_size(stage, cfg["Check"]) != size:
                    raise ValueError("ACP initialize 后主二进制大小变化")
                check_version(stage, cfg)
                with (stage / SIZE_RECORD).open("x") as receipt:
                    receipt.write(f"{size}\n")
                (stage / SIZE_RECORD).chmod(0o644)
                if final.exists() or final.is_symlink():
                    if final.is_symlink() or not final.is_dir():
                        raise ValueError("助手原安装目录无效")
                    exchange(stage, final)
                else:
                    stage.rename(final)
        finally:
            remove_stage(stage)


def terminate(_signum, _frame):
    raise SystemExit(1)


try:
    signal.signal(signal.SIGTERM, terminate)
    config = json.loads(sys.argv[2])
    if sys.argv[1] == "status":
        install_status(config)
    else:
        install(config)
except (OSError, ValueError, RuntimeError, AttributeError, subprocess.SubprocessError) as error:
    sys.exit(str(error))
