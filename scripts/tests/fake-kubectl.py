#!/usr/bin/env python3
"""The kubectl of scripts/tests/restore-db.sh: what restore-db.sh asks of a cluster, with a container as its PostgreSQL.

It keeps the cluster in $FAKE/state.json and notes every call in $FAKE/calls. The API it plays has one session, from
127.0.0.1, and copies the database when it starts read only, as store.CopyForLooking does.

FAKE_JOIN="<seconds> <database>" has somebody connect right after the API was stopped.
"""
import json
import os
import subprocess
import sys
import time

here = os.environ["FAKE"]
box = [os.environ["ENGINE"], "exec"]
path = here + "/state.json"
state = {"api": 1, "web": 1, "read_only": False, "suspend": False, "notes": {}, "log": ""}
if os.path.exists(path):
    state = json.load(open(path))


def leave(code=0):
    with open(path, "w") as file:
        json.dump(state, file)
    sys.exit(code)


def sql(*args):
    command = box + [os.environ["BOX"], "psql", "-XqAt", "-U", "fjord", "-d", "postgres", *args]
    return subprocess.run(command, stdin=subprocess.DEVNULL, capture_output=True, text=True)


def connect(app, database, seconds, *host):
    command = ["psql", "-X", "-U", "fjord", *host, "-d", database, "-c", f"SELECT pg_sleep({seconds})"]
    subprocess.run(box + ["-d", "-e", "PGAPPNAME=" + app, os.environ["BOX"]] + command, check=True, capture_output=True)
    for _ in range(50):
        if sql("-c", f"SELECT 1 FROM pg_stat_activity WHERE application_name = '{app}'").stdout:
            return
        time.sleep(0.1)
    sys.exit(f"{app} did not connect")


args = sys.argv[1:]
with open(here + "/calls", "a") as calls:
    calls.write(" ".join(args).replace("\n", " ") + "\n")
if args[0] == "config":
    print("fake")
    leave()
namespace, verb, rest = args[1], args[2], args[3:]
text = " ".join(rest)
if namespace == "fjord-vms":
    leave()

if verb == "annotate":
    for note in rest:
        if "/" not in note or note.startswith("deploy/"):
            continue
        if note.endswith("-"):
            state["notes"].pop(note[:-1], None)
        else:
            name, value = note.split("=", 1)
            state["notes"][name] = value
elif verb == "patch":
    if namespace == "flux-system":
        state["suspend"] = "true" in rest[-1]
elif verb == "get" and "annotations" in text:
    name = text.split("annotations.")[1].rstrip("}").replace("\\", "")
    print(state["notes"].get(name, ""), end="")
elif verb == "get" and "suspend" in text:
    print("true" if state["suspend"] else "", end="")
elif verb == "get" and "podIP" in text:
    print("127.0.0.1 " if state["api"] else "", end="")
elif verb == "get" and rest[0] == "pods":
    print("pod/fjord-api" if state["api"] else "", end="")
elif verb == "get" and "image}" in text:
    print("ghcr.io/x:" + subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip(), end="")
elif verb == "get" and "FJORD_READ_ONLY" in text:
    print("on" if state["read_only"] else "", end="")
elif verb == "set":
    state["read_only"] = rest[-1].endswith("=on")
elif verb == "scale":
    count = int(rest[-1].split("=")[1])
    if "deploy/fjord-web" in rest:
        state["web"] = count
    if "deploy/fjord-api" in rest:
        sql("-c", "SELECT pg_terminate_backend(pid, 5000) FROM pg_stat_activity WHERE application_name = 'api'")
        state["api"], state["log"] = count, ""
        if not count and os.environ.get("FAKE_JOIN"):
            seconds, database = os.environ["FAKE_JOIN"].split()
            connect("latecomer", database, seconds)
        if count and state["read_only"]:
            for command in "DROP DATABASE IF EXISTS fjord_look WITH (FORCE)", "CREATE DATABASE fjord_look TEMPLATE fjord":
                failed = sql("-c", "SET client_min_messages = warning", "-c", command)
                if failed.returncode:
                    at = "2026/12/28 01:02:03 "
                    state["log"] = f"{at}postgres://fjord:hunter2@db/fjord password=hunter3\n{at}copy the database: {failed.stderr}"
        if count and not state["log"]:
            connect("api", "fjord_look" if state["read_only"] else "fjord", 600, "-h", "127.0.0.1")
elif verb == "rollout":
    if state["log"]:
        print("error: timed out waiting for the condition", file=sys.stderr)
        leave(1)
elif verb == "logs":
    at = "2026/12/28 01:02:03 read only: "
    print(state["log"] or f"{at}would delete DataVolume x\n{at}the list is complete: would create 0, change 0, delete 1, call 0")
elif verb == "exec":
    command = rest[rest.index("--") + 1 :]
    if command[0] == "df":
        print("Filesystem\nx 1 1 99999999 1 /")
        leave()
    stdin = ["-i"] if "-i" in rest else []
    run = box + stdin + ["-e", "PGUSER=fjord", os.environ["BOX"]] + command
    leave(subprocess.run(run, stdin=None if stdin else subprocess.DEVNULL).returncode)
leave()
