# Architecture

kubisect answers one question: which of the differences between two configs breaks this app?
It answers by running the app, so most of the design is about running it many times, quickly,
safely, and in a way that makes the outcomes comparable.

## The path of a search

```
good.yaml ─┐
           ├─ manifest ── delta ── engine ─────────────── report
bad.yaml ──┘  read,       list     │  ▲                   text, Markdown, JSON
              clean,      the      │  │ works / breaks / breaks in another way
              align       changes  ▼  │
                                  adapt ── trial ── sandbox (kind)
                                  fit it     run and   create, watch,
                                  on a       judge     empty
                                  laptop     one config
```

1. **manifest** reads both sides into plain trees. It drops what the API server added, reads
   Secrets as text and puts both sides into the same namespace, so that `web` in staging and
   `web` in prod are the same object.
2. **delta** lists the changes, and can build the config you get when any subset of them is
   applied to the good one. A block that only one side has is one change at first. When it
   turns out to matter, it is taken apart.
3. **engine** decides which config runs next. It runs the good and the bad one first, because
   they show how long this app needs to start and how it looks when it fails.
4. **adapt** makes a config fit on one node: one replica, small requests, local storage, no
   node selectors. Limits stay, because they decide whether an app is killed.
5. **trial** runs one config and says whether the app works.
6. **sandbox** owns the kind cluster. It is the only package that writes to a cluster.
7. **report** hides the secrets and prints.

`cli` and `mcpserver` are two ways in, and `lab` is what they share.

## The search

It is git bisect for a set instead of a history. The changes are put in a row, most suspicious
first. The shortest beginning of that row that breaks the app is found by halving, and its last
change is needed. That one is kept, and the search goes on among the changes before it, until
the kept ones break the app on their own. This also finds changes that only do harm together,
and needs about log2(n) runs for each change it finds. (`reduce`)

How suspicious a change is comes from the failure: an OOM kill points at memory limits, a log
line that names a variable points at that variable. (`suspect`) The guess only sets the order.
When it is right, two or three runs are enough. When it is wrong, it costs a few more, and the
answer is the same.

Five things keep the answer honest:

- **Only the same failure counts.** A config with half of the changes often breaks for reasons
  of its own. Those runs are not evidence. Two failures are the same when Kubernetes reports the
  same kind of problem for the same container, with nearly the same words, and the errors in
  the log match. What an app writes again and again while it waits for another one counts once.
  (`verdict.Same`)
- **The proof goes both ways.** The good config has to break with only the cause in it, and the
  bad config has to work without it.
- **The search goes on until the bad config works.** One failure often hides the next.
- **Only what is needed is blamed.** Before several changes are called one cause, each of them is
  left out once. A run that failed in some other way before is repeated for that, because a
  slow machine can break an app in ways that it normally does not break.
- **Every cause has to matter in the bad config.** A half-changed config can fail in a way that
  no real config does. Such causes are dropped at the end.

## Judging one config

`trial` starts from an empty cluster, applies the config and keeps reading the state until it
is clear how things are. `verdict` turns the state into a list of failures and
sorts them by what is more likely to be the reason for the others: a missing Secret before a
crash, a crash before a failed readiness probe.

There is no fixed waiting time. The first run of the good config shows how long this app needs
to come up. The first run of the bad config shows how long it needs to break. From then on a
working config has to last a third longer than that, and the good config is run again if it was
not watched for long enough. Time spent on pulling images never counts.

One crash proves nothing. Many apps end when their database is not there yet, and work when
Kubernetes starts them again. So a program gets a second try, which has to last longer than the
first one did. If the good config needs such a restart, the later runs may have one, too. Only
the very failure that is being looked for ends a run at once.

## Fixes

A rule reads the evidence and suggests a repair: a volume for the folder a log line names, the
port that the container opens, the verb that the API server refused. (`fix`) Rules may be
wrong, because every suggestion is run like any other config. When a fix gets the app one step
further, the rule sees the new failure and may improve on it.

Fixes are ranked by: it works, it gives up no security, it changes few lines. `posture` compares
what both configs protect against. Some things are refused before they are run, whatever they
would repair: privileged containers, host paths, cluster-admin, wildcard permissions.

## What it must never do

- **Touch a cluster that is not its own.** kubisect does not read your kubeconfig. It talks to
  the API server of the kind cluster it made, only on a loopback address, and only when the
  cluster carries its marker. The marker is checked again before every write.
- **Let test pods reach anything real.** Prod manifests come with prod addresses and prod
  credentials. A firewall rule on the node cuts pods off from everything outside of the
  cluster, below any NetworkPolicy. The DNS server of the cluster says that outside names do not
  exist, so that apps notice at once and do not wait.
- **Print secrets.** All output goes through `redact`, also the logs of the app and what an
  agent gets to see.
- **Apply a fix.** It shows a diff, or writes a file that you name.

## What it cannot find

- Problems that need more than one node, real load, cloud load balancers or real data.
- Differences outside of the files: another Kubernetes version, admission webhooks, node images.
- An app that is up and wrong, unless you say how to tell with `--check`.

Changes that make no difference on one node are listed in every report, so that "not found"
does not look like "not there".

## Why it is built like this

| Choice | Instead of | Because |
|---|---|---|
| Running the app | Rules or a language model that read the config | Reading finds suspects. Only running it finds out |
| kind as a library | An existing cluster | Nothing to install, nothing to break, the same start every time |
| Resetting one cluster | A new cluster per experiment | About one second instead of thirty |
| Plain trees | Typed Go structs | Works for every kind and version, also for custom resources |
| An MCP server | A model built in | Your agent has ideas already, what it lacks is a way to test them. And no API key is needed |
