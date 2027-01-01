"""Run ShareBridge release checks from the repository root.

make test-release-local runs the automated checks. For the full gate,
export RELEASE_DIR to a new directory outside the checkout and run
python3 scripts/test_release.py template. Copy the synthetic album's
original files into originals/ (at least two files, no subdirectories).
Set single in results.json to the original filename for the file download.

For each platform and policy, enter the browser version and set
gallery_preview to true after viewing the preview. Save each download
at its path relative to RELEASE_DIR. Record its observed transport
(direct for direct, relay for relay-only) and set complete to true only
after it finishes. Use separate files for each row. The ZIP must contain
every original exactly once under its original filename.

Run python3 scripts/test_release.py evidence to check results.json against
HEAD and compare SHA-256 hashes. Run make test-release for both checks.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import zipfile
import zlib

ROOT = Path(__file__).resolve().parents[1]
ROWS = {
    f"{platform}/{policy}": transport
    for platform in ("chrome", "firefox", "safari", "ios-safari", "android-chrome")
    for policy, transport in (("direct", "direct"), ("relay-only", "relay"))
}
CHROME_TESTS = ("TestE2EDirectLoopback", "TestE2ERelayLoopback", "TestRecipientPasswords")


def local():
    def run(*args, cwd=ROOT):
        print("+", cwd.name, *args, flush=True)
        subprocess.run(args, cwd=cwd, check=True)

    run(sys.executable, "-B", "scripts/test_release_test.py")
    changed = subprocess.check_output(
        ["git", "diff", "--name-only", "--diff-filter=ACMRT", "-z", "HEAD", "--", "*.go"],
        cwd=ROOT,
    )
    for name in os.fsdecode(changed).split("\0"):
        if name and subprocess.check_output(["gofmt", "-l", ROOT / name]):
            raise ValueError(f"run gofmt on {name}")

    for module, binary in (("gateway", "gateway"), ("signaling-server", "server")):
        cwd = ROOT / module
        run("go", "test", "./...", "-count=1", cwd=cwd)
        if module == "gateway":
            run("go", "test", "-race", "./internal/transfer", "./internal/peer",
                "./internal/relaychannel", "./internal/multilane", "-count=1", cwd=cwd)
        run("go", "vet", "./...", cwd=cwd)
        run("go", "build", "-o", os.devnull, f"./cmd/{binary}", cwd=cwd)
    run("npm", "test", cwd=ROOT / "signaling-server/web")
    chrome_tests(ROOT / "gateway")
    run("git", "diff", "--check", "HEAD")
    run("git", "status", "--short")


def chrome_tests(cwd):
    command = ["go", "test", "-v", "-tags=e2eparity", "./internal/e2eparity", "-count=1",
               "-run", f"^({'|'.join(CHROME_TESTS)})$"]
    print("+", cwd.name, *command, flush=True)
    result = subprocess.run(command, cwd=cwd, stdout=subprocess.PIPE, text=True)
    print(result.stdout, flush=True)
    result.check_returncode()
    # go test exits 0 when -run matches nothing.
    missing = [name for name in CHROME_TESTS if f"--- PASS: {name} " not in result.stdout]
    if missing:
        raise ValueError(f"Chrome tests did not pass: {', '.join(missing)}")


def template(directory, sha):
    (directory / "originals").mkdir(parents=True, exist_ok=True)
    single = "retro-theme.png"
    rows = {}
    for key in ROWS:
        (directory / key).mkdir(parents=True, exist_ok=True)
        rows[key] = {
            "version": "",
            "gallery_preview": False,
            "file": {"transport": "", "complete": False, "path": f"{key}/{single}"},
            "album": {"transport": "", "complete": False, "path": f"{key}/album.zip"},
        }
    with (directory / "results.json").open("x") as output:
        json.dump({"sha": sha, "single": single, "rows": rows}, output, indent=2)
        output.write("\n")


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate JSON key {key}")
        result[key] = value
    return result


def digest(stream):
    checksum = hashlib.sha256()
    for chunk in iter(lambda: stream.read(1024 * 1024), b""):
        checksum.update(chunk)
    return checksum.digest()


def verify_album(path, originals):
    # zipfile accepts leading junk that macOS refuses to open.
    with path.open("rb") as stream:
        if stream.read(4) != b"PK\x03\x04":
            raise ValueError(f"{path} does not start with a ZIP entry")
    with zipfile.ZipFile(path) as album:
        if sorted(album.namelist()) != sorted(originals):
            raise ValueError(f"{path} must contain each original exactly once")
        for name, expected in originals.items():
            with album.open(name) as member:
                if digest(member) != expected:
                    raise ValueError(f"SHA-256 mismatch in {path} for {name}")


def file_id(path):
    stat = path.stat()
    return stat.st_dev, stat.st_ino


def evidence(directory, sha):
    data = json.loads((directory / "results.json").read_text(), object_pairs_hook=unique_object)
    if data["sha"] != sha:
        raise ValueError(f"results.json must match HEAD {sha}")
    rows = data["rows"]
    if not isinstance(rows, dict):
        raise ValueError("rows must be a JSON object")
    if rows.keys() != ROWS.keys():
        raise ValueError(f"missing rows {ROWS.keys() - rows.keys()}, unexpected rows {rows.keys() - ROWS.keys()}")
    originals = {}
    used = set()
    for path in (directory / "originals").iterdir():
        if path.name == ".DS_Store":
            continue
        if not path.is_file() or path.is_symlink():
            raise ValueError(f"expected an original file at {path}")
        with path.open("rb") as stream:
            originals[path.name] = digest(stream)
            used.add(file_id(path))
    if len(originals) < 2 or data["single"] not in originals:
        raise ValueError("originals/ must contain at least two files including single")

    for key, transport in ROWS.items():
        row = rows[key]
        if not isinstance(row["version"], str) or not row["version"].strip():
            raise ValueError(f"{key} needs a browser version")
        if row["gallery_preview"] is not True:
            raise ValueError(f"{key} gallery preview incomplete")
        for kind in ("file", "album"):
            item = row[kind]
            if item["transport"] != transport or item["complete"] is not True:
                raise ValueError(f"{key} needs a completed {kind} download via {transport}")
            relative = Path(item["path"])
            path = (directory / relative).resolve()
            if relative.is_absolute() or directory not in path.parents or not path.is_file():
                raise ValueError(f"{key} needs a {kind} file inside RELEASE_DIR at {relative}")
            identity = file_id(path)
            if identity in used:
                raise ValueError(f"{key} reuses {relative}, save a separate {kind} download")
            used.add(identity)
            if kind == "album":
                verify_album(path, originals)
            else:
                with path.open("rb") as stream:
                    if digest(stream) != originals[data["single"]]:
                        raise ValueError(f"SHA-256 mismatch for {path}")
        print(f"Verified {key} {row['version']}")


def head():
    return subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=ROOT, text=True).strip()


def candidate():
    if subprocess.check_output(["git", "status", "--porcelain", "--untracked-files=all"], cwd=ROOT):
        raise ValueError("full release checks require a clean checkout")
    return head()


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("full", "local", "template", "evidence"))
    command = parser.parse_args().command
    if command == "local":
        return local()
    if not os.environ.get("RELEASE_DIR"):
        parser.error("set RELEASE_DIR and run python3 scripts/test_release.py template")
    directory = Path(os.environ["RELEASE_DIR"]).resolve()
    if ROOT == directory or ROOT in directory.parents:
        parser.error("RELEASE_DIR must be outside the checkout")
    sha = head()
    if command == "template":
        template(directory, sha)
        return
    if command == "full":
        sha = candidate()
        local()
    evidence(directory, sha)
    if command == "full":
        if candidate() != sha:
            raise ValueError("HEAD changed during release checks")
        print(f"Release checks passed for {sha}")


if __name__ == "__main__":
    try:
        main()
    except KeyError as error:
        sys.exit(f"Missing field in results.json: {error}")
    except (OSError, ValueError, TypeError, RuntimeError, subprocess.CalledProcessError,
            zipfile.BadZipFile, zlib.error) as error:
        sys.exit(f"Release check failed: {error}")
