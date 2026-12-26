#!/usr/bin/env python3
"""A/B test: Claude Code with and without ASTartes on pinned open-source repos.

  run.py validate            check tasks: mutations break the tests, answers exist, reference solutions pass
  run.py run [options]       run the agents (costs money); resumes in --out
  run.py report --out DIR    summarise results
"""
import argparse
import collections
import concurrent.futures
import json
import os
import pathlib
import random
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
SPEC = json.loads((HERE / "tasks.json").read_text())
TASKS = {t["id"]: t for t in SPEC["tasks"]}
VENV_LOCK = threading.Lock()
ARMS = ("baseline", "astartes", "mcp")  # mcp = server only, without skill

ANSWER_FORMAT = """

Do not modify any files. End your reply with exactly one line of JSON:
{"answer": ["path/from/repo/root.ext:function_name", ...]}
Use the bare function name without class, namespace or receiver."""
FIX_FORMAT = """

Edit the source directly. Do not build or run tests; the fix is tested afterwards. Do not change tests."""
REFACTOR_FORMAT = """

Edit the source directly. Do not build or run tests; the result is checked afterwards."""
FORMATS = {"fix": FIX_FORMAT, "refactor": REFACTOR_FORMAT}


def sh(cmd, cwd=None, env=None, timeout=1800):
    return subprocess.run(cmd, cwd=cwd, env=env, timeout=timeout, text=True,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT)


def must(cmd, **kw):
    r = sh(cmd, **kw)
    if r.returncode:
        sys.exit(f"failed: {' '.join(map(str, cmd))}\n{r.stdout[-3000:]}")
    return r.stdout


def source(cache, name):
    """Pinned checkout of a repo; cloned on first use."""
    spec, dst = SPEC["repos"][name], cache / "repos" / name
    if not dst.exists():
        dst.parent.mkdir(parents=True, exist_ok=True)
        tmp = pathlib.Path(tempfile.mkdtemp(dir=dst.parent))
        must(["git", "clone", "-q", "--depth", "1", "--branch", spec["tag"], spec["url"], str(tmp / "r")])
        for sub in spec.get("submodules", []):
            must(["git", "submodule", "update", "--init", "--depth", "1", sub], cwd=tmp / "r")
        (tmp / "r").rename(dst)
        tmp.rmdir()
    head = must(["git", "rev-parse", "HEAD"], cwd=dst).strip()
    if head != spec["commit"]:
        sys.exit(f"{name}: expected {spec['commit']}, found {head}")
    return dst


def workspace(cache, task, dst, mutate=True):
    """Copy of the repo with the bug injected and a history that hides it."""
    src = source(cache, task["repo"])
    shutil.copytree(src, dst, symlinks=True, ignore=shutil.ignore_patterns(".git", ".gitmodules", ".astartes"))
    for rel in task.get("check_only", []):
        shutil.rmtree(dst / rel)
    m = task.get("mutation")
    if m and mutate:
        f = dst / m["file"]
        text = f.read_text()
        if text.count(m["old"]) != 1:
            sys.exit(f"{task['id']}: mutation matches {text.count(m['old'])} times")
        f.write_text(text.replace(m["old"], m["new"]))
    must(["git", "init", "-q"], cwd=dst)
    (dst / ".git/info/exclude").write_text(".astartes/\n/.claude/\n/bin/astartes\n")
    must(["git", "add", "-A"], cwd=dst)
    must(["git", "-c", "user.name=bench", "-c", "user.email=bench@localhost", "-c", "commit.gpgsign=false",
          "commit", "-q", "-m", "import"], cwd=dst)


def rust_path():
    """PATH with a working rustc; falls back to rustup toolchains if the default one is broken."""
    toolchains = sorted((pathlib.Path.home() / ".rustup/toolchains").glob("*/bin"))
    for prefix in ["", *(f"{t}{os.pathsep}" for t in toolchains)]:
        path = prefix + os.environ["PATH"]
        rustc = shutil.which("rustc", path=path)
        if rustc and sh([rustc, "-vV"]).returncode == 0:
            return path
    sys.exit("no working rustc found")


def sources(ws, pattern):
    """Files of the repo itself, without .git, .claude and the like."""
    return [f for f in ws.glob(pattern) if f.is_file() and not any(p.startswith(".") for p in f.relative_to(ws).parts)]


def solve(task, ws):
    """Apply the reference solution of a refactoring."""
    for rule in task["solution"]:
        for f in sources(ws, rule["glob"]):
            old = f.read_text()
            new = re.sub(rule["pattern"], rule["repl"], old)
            if new != old:
                f.write_text(new)


def calls(ws, spec):
    """All name(...) texts per file, without comments and whitespace."""
    out = {}
    for f in sources(ws, spec["glob"]):
        text = re.sub(r"/\*.*?\*/|//[^\n]*", "", f.read_text(), flags=re.S)
        for m in re.finditer(r"\b(?:%s)\s*\(" % "|".join(spec["names"]), text):
            depth, i = 1, m.end()
            while depth and i < len(text):
                depth += {"(": 1, ")": -1}.get(text[i], 0)
                i += 1
            call = re.sub(r"\s+", "", text[m.start():i])
            if not re.search(spec.get("ignore", "$^"), call):
                out.setdefault(str(f.relative_to(ws)), []).append(call)
    return {k: sorted(v) for k, v in out.items()}


def check_refactor(cache, task, ws):
    """Compare the code with the reference solution, then build it. Returns (ok, log)."""
    for rule in task.get("absent", []):
        for f in sources(ws, rule["glob"]):
            if m := re.search(rule["pattern"], f.read_text()):
                return False, f"{f.relative_to(ws)} still contains {m.group()}"
    if spec := task.get("equal_calls"):
        ref = pathlib.Path(tempfile.mkdtemp(prefix="ab-ref-"))
        try:
            shutil.copytree(source(cache, task["repo"]), ref / "r", symlinks=True, ignore=shutil.ignore_patterns(".git"))
            solve(task, ref / "r")
            want, got = calls(ref / "r", spec), calls(ws, spec)
        finally:
            shutil.rmtree(ref, ignore_errors=True)
        for f in sorted(want.keys() | got.keys()):
            if want.get(f) != got.get(f):
                return False, f"{f}: expected {want.get(f)}, found {got.get(f)}"
    return check_fix(cache, task, ws)


def check_fix(cache, task, ws):
    """Run the original tests against the workspace. Returns (ok, log)."""
    src = source(cache, task["repo"])
    for rel in task.get("restore", []) + task.get("check_only", []):
        dst = ws / rel
        if (src / rel).is_dir():
            shutil.rmtree(dst, ignore_errors=True)
            shutil.copytree(src / rel, dst, symlinks=True)
        else:
            shutil.copy2(src / rel, dst)
    if "append" in task:
        with open(ws / task["append"]["file"], "a") as f:
            f.write(task["append"]["text"])
    venv = cache / "venv"
    with VENV_LOCK:
        if task["repo"] == "click" and not (venv / "ok").exists():
            must([sys.executable, "-m", "venv", str(venv)])
            must([str(venv / "bin/pip"), "install", "-q", "pytest==8.3.4", "click==8.1.8"])
            (venv / "ok").touch()
    build = tempfile.mkdtemp(prefix="ab-build-")
    subst = lambda s: s.replace("{venv}", str(venv)).replace("{build}", build).replace("{cache}", str(cache))
    env = {**os.environ, **{k: subst(v) for k, v in task.get("env", {}).items()}}
    if SPEC["repos"][task["repo"]]["lang"] == "rust":
        env["PATH"] = rust_path()
    log = ""
    try:
        for cmd in task["check"]:
            r = sh([subst(c) for c in cmd], cwd=ws, env=env)
            log += r.stdout
            if r.returncode:
                return False, log
        return True, log
    except subprocess.TimeoutExpired:
        return False, log + "\ntimeout"
    finally:
        shutil.rmtree(build, ignore_errors=True)


def normalise(item):
    path, _, fn = str(item).partition(":")
    fn = re.split(r"::|\.", fn.strip().split("(")[0])[-1]
    return path.strip().removeprefix("./") + ":" + fn


def score_answer(task, text):
    """F1 against the ground truth; optional items count neither way."""
    got = None
    for line in re.findall(r'\{[^{}]*"answer"[^{}]*\}', text or ""):
        try:
            got = json.loads(line)["answer"]
        except (ValueError, KeyError):
            pass
    if got is None:
        return 0.0
    got = {normalise(g) for g in ([got] if isinstance(got, str) else got)}
    got -= set(task.get("optional", []))
    truth = set(task["answer"])
    return 2 * len(got & truth) / (len(got) + len(truth))


def setup_arm(arm, ws, binary):
    """Returns the MCP config of the arm."""
    if arm == "baseline":
        return {"mcpServers": {}}
    (ws / "bin").mkdir(exist_ok=True)
    shutil.copy2(binary, ws / "bin/astartes")
    if arm == "astartes":
        shutil.copytree(ROOT / ".claude/skills/astartes", ws / ".claude/skills/astartes")
    must([str(ws / "bin/astartes"), "index", "-root", str(ws)])
    return {"mcpServers": {"astartes": {"command": str(ws / "bin/astartes"), "args": ["serve", "-root", str(ws)]}}}


def run_one(a, cache, binary, task, arm, rep, out):
    tmp = pathlib.Path(tempfile.mkdtemp(prefix="ab-")).resolve()
    ws = tmp / task["repo"]
    try:
        workspace(cache, task, ws)
        mcp = setup_arm(arm, ws, binary)
        prompt = task["prompt"] + FORMATS.get(task["type"], ANSWER_FORMAT)
        cmd = ["claude", "-p", prompt, "--model", a.model, "--output-format", "stream-json", "--verbose",
               "--setting-sources", "project", "--strict-mcp-config", "--mcp-config", json.dumps(mcp),
               "--permission-mode", a.permission_mode, "--no-session-persistence",
               "--disallowedTools", "WebFetch,WebSearch", "--max-budget-usd", str(a.max_usd_per_run)]
        if a.effort:
            cmd += ["--effort", a.effort]
        if arm != "baseline":
            cmd += ["--allowedTools", "mcp__astartes"]
        env = {k: v for k, v in os.environ.items() if not k.startswith(("CLAUDECODE", "CLAUDE_CODE_", "CLAUDE_PROJECT"))
               or k == "CLAUDE_CODE_OAUTH_TOKEN"}
        env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
        start = time.time()
        try:
            p = subprocess.run(cmd, cwd=ws, env=env, text=True, stdin=subprocess.DEVNULL,
                               capture_output=True, timeout=a.timeout)
            stdout, stderr, timed_out = p.stdout, p.stderr, False
        except subprocess.TimeoutExpired as e:
            stdout, stderr, timed_out = (e.stdout or b"").decode(errors="replace"), "timeout", True
        seconds = round(time.time() - start, 1)
        (out / "transcripts").mkdir(parents=True, exist_ok=True)
        (out / "transcripts" / f"{task['id']}.{arm}.{rep}.jsonl").write_text(stdout)

        tools, denied, result, init = collections.Counter(), 0, {}, {}
        for line in stdout.splitlines():
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            if ev.get("type") == "assistant":
                for b in ev["message"].get("content", []):
                    if b.get("type") == "tool_use":
                        tools[b["name"]] += 1
            elif ev.get("type") == "system" and ev.get("subtype") == "init":
                init = ev
            elif ev.get("type") == "result":
                result = ev
                denied = len(ev.get("permission_denials", []))
        tok = collections.Counter()
        for m in result.get("modelUsage", {}).values():
            for k in ("inputTokens", "outputTokens", "cacheReadInputTokens", "cacheCreationInputTokens"):
                tok[k] += m.get(k, 0)
        # Limits are a failed task; anything else is a broken run and is not scored.
        limit = timed_out or str(result.get("subtype", "")).startswith("error_max")
        if not limit and (not result or result.get("is_error")):
            return {"error": (str(result.get("result", "")) + stderr)[-500:]}
        mcp_ok = [s.get("status") for s in init.get("mcp_servers", []) if s.get("name") == "astartes"]
        if arm != "baseline" and mcp_ok not in (["connected"], ["pending"]):
            return {"error": f"astartes MCP server not connected: {mcp_ok}"}

        if limit:
            score, log = 0.0, "limit reached"
        elif task["type"] in FORMATS:
            log = must(["git", "diff"], cwd=ws)
            ok, test_log = (check_fix if task["type"] == "fix" else check_refactor)(cache, task, ws)
            score, log = float(ok), log + "\n" + test_log[-1500:]
        else:
            score, log = score_answer(task, result.get("result")), result.get("result")
        return {"task": task["id"], "repo": task["repo"], "type": task["type"], "arm": arm, "rep": rep,
                "score": score, "success": score > 0.999, "limit": limit, "timed_out": timed_out,
                "cost_usd": result.get("total_cost_usd"), "turns": result.get("num_turns"),
                "seconds": seconds, "input": tok["inputTokens"], "output": tok["outputTokens"],
                "cache_read": tok["cacheReadInputTokens"], "cache_write": tok["cacheCreationInputTokens"],
                "tools": dict(tools), "denied": denied, "models": sorted(result.get("modelUsage", {})),
                "claude_version": init.get("claude_code_version"), "log": log}
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def load(out):
    f = out / "results.jsonl"
    return [json.loads(x) for x in f.read_text().splitlines()] if f.exists() else []


def cmd_run(a, cache):
    out = a.out or HERE / "results" / time.strftime("%Y%m%d-%H%M%S")
    out.mkdir(parents=True, exist_ok=True)
    config = {"model": a.model, "effort": a.effort, "max_usd_per_run": a.max_usd_per_run,
              "permission_mode": a.permission_mode}
    cfg = out / "config.json"
    if cfg.exists() and json.loads(cfg.read_text()) != config:
        sys.exit(f"{out} was started with other settings: {cfg.read_text()}")
    cfg.write_text(json.dumps(config))
    binary = out / "astartes"
    if not binary.exists():  # one build for the whole experiment
        must(["go", "build", "-o", str(binary), "./cmd/astartes"], cwd=ROOT)
    results = load(out)
    done = {(r["task"], r["arm"], r["rep"]) for r in results}
    spent = sum(r["cost_usd"] or 0 for r in results)
    rng, plan = random.Random(1), []
    for rep in range(a.reps):
        for t in rng.sample(a.tasks, len(a.tasks)):  # arms of a pair run back to back, in random order
            plan += [(t, arm, rep) for arm in rng.sample(a.arms, len(a.arms))]
    plan = [p for p in plan if p not in done]
    print(f"{len(plan)} runs, model {a.model}, results in {out}")
    for name in {TASKS[t]["repo"] for t, _, _ in plan}:  # clone before the threads start
        source(cache, name)
    lock, state = threading.Lock(), {"spent": spent, "errors": 0, "n": 0, "stop": ""}

    def work(job):
        t, arm, rep = job
        with lock:
            if state["spent"] >= a.max_usd:
                state["stop"] = f"${state['spent']:.2f} spent, limit ${a.max_usd}; raise --max-usd"
            if state["stop"]:
                return
        r = run_one(a, cache, binary, TASKS[t], arm, rep, out)
        with lock:
            state["n"] += 1
            head = f"[{state['n']}/{len(plan)}] {t} {arm} #{rep}"
            if "error" in r:
                state["errors"] += 1
                print(f"{head} ERROR {r['error']}", flush=True)
                if state["errors"] >= 3:
                    state["stop"] = "3 errors in a row"
                return
            state["errors"] = 0
            state["spent"] += r["cost_usd"] or 0
            with open(out / "results.jsonl", "a") as f:
                f.write(json.dumps(r) + "\n")
            print(f"{head} score {r['score']:.2f} ${r['cost_usd'] or 0:.3f} {r['turns']} turns "
                  f"(total ${state['spent']:.2f})", flush=True)

    with concurrent.futures.ThreadPoolExecutor(a.jobs) as pool:
        list(pool.map(work, plan))
    if state["stop"]:
        print(f"stopped: {state['stop']}. Continue with --out {out}")
    report(out)


def report(out):
    rows = load(out)
    arms = [x for x in ARMS if any(r["arm"] == x for r in rows)]
    if "baseline" not in arms or len(arms) < 2:
        return print("not enough results for a comparison")
    mean = lambda xs: sum(xs) / len(xs)
    metrics = {
        "cost (USD)": lambda r: r["cost_usd"] or 0,
        "new tokens": lambda r: r["input"] + r["cache_write"] + r["output"],
        "all tokens": lambda r: r["input"] + r["cache_write"] + r["cache_read"] + r["output"],
        "output tokens": lambda r: r["output"],
        "turns": lambda r: r["turns"] or 0,
        "seconds": lambda r: r["seconds"],
        "denied calls": lambda r: r["denied"],
    }
    lines = [f"# A/B result: {json.loads((out / 'config.json').read_text())['model']}", ""]
    for arm in arms[1:]:
        cell = collections.defaultdict(dict)  # only repetitions finished in both arms
        for r in rows:
            cell[r["task"], r["rep"]][r["arm"]] = r
        by_task = collections.defaultdict(list)
        for (t, _), c in sorted(cell.items()):
            if "baseline" in c and arm in c:
                by_task[t].append((c["baseline"], c[arm]))
        if not by_task:
            continue
        n = sum(map(len, by_task.values()))
        lines += [f"## {arm} vs. baseline: {len(by_task)} tasks, {n} pairs", "",
                  f"| per run | baseline | {arm} | change | 95% CI |", "|---|---|---|---|---|"]
        rng = random.Random(1)
        for name, f in metrics.items():
            per = [(mean([f(b) for b, _ in ps]), mean([f(x) for _, x in ps])) for ps in by_task.values()]
            change = lambda s: 100 * (sum(x for _, x in s) / max(1e-9, sum(b for b, _ in s)) - 1)
            boot = sorted(change(rng.choices(per, k=len(per))) for _ in range(4000))  # resample tasks
            b, x = mean([p[0] for p in per]), mean([p[1] for p in per])
            fmt = "{:.3f}" if "USD" in name else "{:,.1f}" if name in ("turns", "denied calls") else "{:,.0f}"
            delta = f"{change(per):+.0f}%" if b else "–"
            ci = f"{boot[100]:+.0f}% … {boot[3899]:+.0f}%" if b and len(per) >= 5 else "–"
            lines.append(f"| {name} | {fmt.format(b)} | {fmt.format(x)} | {delta} | {ci} |")
        pairs = [p for ps in by_task.values() for p in ps]
        lines += [f"| solved | {sum(b['success'] for b, _ in pairs)}/{n} | {sum(x['success'] for _, x in pairs)}/{n} | | |",
                  f"| mean score | {mean([b['score'] for b, _ in pairs]):.2f} | {mean([x['score'] for _, x in pairs]):.2f} | | |", ""]
        for key in ("type", "repo"):
            lines += [f"| {key} | cost change | solved baseline | solved {arm} |", "|---|---|---|---|"]
            groups = collections.defaultdict(list)
            for b, x in pairs:
                groups[b[key]].append((b, x))
            for g, ps in sorted(groups.items()):
                cb, cx = sum(b["cost_usd"] or 0 for b, _ in ps), sum(x["cost_usd"] or 0 for _, x in ps)
                lines.append(f"| {g} | {100 * (cx / max(1e-9, cb) - 1):+.0f}% | {sum(b['success'] for b, _ in ps)}/{len(ps)} | {sum(x['success'] for _, x in ps)}/{len(ps)} |")
            lines.append("")
        unused = sum(not any(k.startswith("mcp__astartes") for k in x["tools"]) for _, x in pairs)
        lines += [f"{arm} runs that never called an astartes tool: {unused}/{n}", ""]
    if any(r["timed_out"] for r in rows):
        lines.append("Timed-out runs report no tokens or cost; the token and cost figures above are too low for them.")
    text = "\n".join(lines)
    (out / "report.md").write_text(text + "\n")
    print("\n" + text)


def validate_one(a, cache, t):
    if t["type"] == "fix":
        res, logs = [], []
        for mutate in (False, True):
            with tempfile.TemporaryDirectory(prefix="ab-") as d:
                ws = pathlib.Path(d).resolve() / t["repo"]
                workspace(cache, t, ws, mutate)
                ok, log = check_fix(cache, t, ws)
                res.append(ok)
                logs.append(log)
        ok, note = res == [True, False], f"original passes: {res[0]}, with bug passes: {res[1]}"
        if not ok or a.verbose:
            note += "\n" + "\n---\n".join(x[-1500:] for x in logs)
        return ok, note
    if t["type"] == "refactor":
        with tempfile.TemporaryDirectory(prefix="ab-") as d:
            ws = pathlib.Path(d).resolve() / t["repo"]
            workspace(cache, t, ws)
            before, _ = check_refactor(cache, t, ws)
            solve(t, ws)
            files = len(must(["git", "diff", "--name-only"], cwd=ws).split())
            after, log = check_refactor(cache, t, ws)
        note = f"original passes: {before}, solution ({files} files) passes: {after}"
        return (before, after) == (False, True), note + ("" if after else "\n" + log[-1500:])
    src = source(cache, t["repo"])
    missing = [x for x in t["answer"] + t.get("optional", [])
               if not re.search(r"\b" + re.escape(x.split(":")[1]) + r"\b", (src / x.split(":")[0]).read_text())]
    perfect = score_answer(t, json.dumps({"answer": t["answer"]}))
    return not missing and perfect == 1, f"missing: {missing}" if missing else ""


def cmd_validate(a, cache):
    tasks = [TASKS[i] for i in a.tasks]
    for name in {t["repo"] for t in tasks}:  # clone before the threads start
        source(cache, name)
    bad = 0
    with concurrent.futures.ThreadPoolExecutor(3) as pool:
        for t, (ok, note) in zip(tasks, pool.map(lambda t: validate_one(a, cache, t), tasks)):
            bad += not ok
            print("ok  " if ok else "FAIL", t["id"], note, flush=True)
    sys.exit(bool(bad))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("cmd", choices=["validate", "run", "report"])
    p.add_argument("--tasks", default="", help="comma-separated ids, repos or types; default all")
    p.add_argument("--arms", default="baseline,astartes", help=f"from {','.join(ARMS)}")
    p.add_argument("--reps", type=int, default=3)
    p.add_argument("--model", default="sonnet")
    p.add_argument("--effort", default="")
    p.add_argument("--max-usd", type=float, default=25, help="stop the experiment after this much")
    p.add_argument("--max-usd-per-run", type=float, default=1.5)
    p.add_argument("--jobs", type=int, default=3, help="parallel runs")
    p.add_argument("--permission-mode", default="acceptEdits", help="of the agents, same for all arms")
    p.add_argument("--timeout", type=int, default=900, help="seconds per run")
    p.add_argument("--cache", type=pathlib.Path, default=pathlib.Path.home() / ".cache/astartes-ab")
    p.add_argument("--out", type=pathlib.Path, help="result directory; an existing one is resumed")
    p.add_argument("--verbose", action="store_true")
    a = p.parse_args()
    want = [w for w in a.tasks.split(",") if w]
    a.tasks = [i for i, t in TASKS.items() if not want or {i, t["repo"], t["type"]} & set(want)]
    a.arms = a.arms.split(",")
    if not a.tasks or not set(a.arms) <= set(ARMS):
        p.error("unknown task or arm")
    a.out = a.out and a.out.resolve()
    if a.cmd == "report":
        if not a.out:
            p.error("report needs --out")
        return report(a.out)
    {"run": cmd_run, "validate": cmd_validate}[a.cmd](a, a.cache.resolve())


main()
