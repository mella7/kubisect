# kubisect

![status: in development](https://img.shields.io/badge/status-in%20development-orange)

Find the change that broke your Kubernetes app, by experiment.

> **Still in development.** It solves all of its [examples](examples), but it has not seen many
> real apps yet. Commands, flags and output can still change. If it gets your app wrong, please
> [open an issue](https://github.com/mella7/kubisect/issues).

It works in staging and breaks in prod. There are 39 differences between the two. One of them
is the reason, and the rest is noise.

`kubisect` takes both configs and finds the one that matters. It does not guess. It runs your
app in a throwaway [kind](https://kind.sigs.k8s.io) cluster, again and again, with fewer and
fewer of the differences in it, until only the ones that break it are left. Then it tests
repairs in the same way and shows you the best one that works.

<!-- A real run, drawn from its recorded output: kubisect fix --node-image kindest/node:v1.37.0 staging.yaml prod.yaml, with Podman -->
![kubisect finds the one of 39 differences that breaks the app, proves it, and shows a fix that works](docs/demo.svg)

This is the [shop example](examples/shop) on a laptop with 8 GB of memory. It took 1:43 minutes,
half of that to start the cluster and to remove it. The part of the report that is cut off here
lists the 12 differences that cannot be tested on one node.

## Install

```sh
go install github.com/mella7/kubisect/cmd/kubisect@latest
```

You need Docker or Podman, and about 1 GB of free memory for the test cluster. The first run
also downloads the image of that cluster, which takes a while.

## Use it

Both configs can be a file, a folder, or `-` for standard input. For Helm and Kustomize, let
the shell do the rendering:

```sh
kubisect fix <(helm template shop . -f staging.yaml) <(helm template shop . -f prod.yaml)
kubisect fix <(kubectl kustomize overlays/staging) <(kubectl kustomize overlays/prod)
kubisect fix <(git show v1.4:deploy.yaml) deploy.yaml      # the last release against this one
```

| Command | What it does |
|---|---|
| `kubisect diff GOOD BAD` | List the differences. Instant, runs nothing |
| `kubisect find GOOD BAD` | Find the differences that break the app, and prove it |
| `kubisect fix GOOD BAD` | The same, then test repairs and show the best one |
| `kubisect mcp` | Let a coding agent do all this |
| `kubisect clean` | Remove a test cluster that was kept |

The flags you are most likely to need:

| Flag | For |
|---|---|
| `--check 'CMD'` | Apps that are up and still wrong. The command has to succeed when all is well. `KUBECONFIG` points to the test cluster |
| `--with FILE` | Things your app needs that are not in the files, such as a test database |
| `--watch 5m` | Failures that take a while to show up |
| `--allow-egress` | Apps that need the network outside of the cluster |
| `--keep` | Keep the test cluster, so that the next run starts at once |
| `--out FILE` | Write the bad config with the best fix in it |
| `-o json`, `-o markdown` | Scripts and pull requests |

Images that your Docker already has are copied into the test cluster. That is also how private
images work: `docker pull` them first.

Exit codes: 0 found it, 1 error, 3 the bad config works here, 4 the good config does not work
here, 5 stopped early.

## With a coding agent

Agents have plenty of ideas for a fix and no way to know which one works. This gives them one:

```sh
claude mcp add kubisect -- kubisect mcp
```

The agent gets three tools: `compare_configs`, `find_cause` and `test_fix`. The last one runs
the agent's own idea and answers whether the app works with it, what is still wrong if it does
not, and what the fix gives up in security. kubisect itself needs no API key and sends nothing
anywhere.

## Is it safe?

- It never touches your clusters. It does not read your kubeconfig, and only talks to the kind
  cluster that it made on your machine.
- Pods in the test cluster cannot reach anything outside of it. Your prod manifests can keep
  their prod addresses.
- Secrets are hidden in everything it prints, also in the logs of your app.
- It never applies a fix. You get a diff.
- It does not suggest to make things work by switching security off. Fixes that weaken something
  say so and are listed last. Privileged containers, host paths and cluster-admin are refused.

## What it cannot do

It tests on one node, so it cannot find problems that need several of them, real load, cloud
load balancers or real data. It cannot see differences that are not in the files, such as an
admission webhook that only prod has. Every report lists the changes that could not be tested,
so that you know what is left to check.

It also needs one config that works. If the app cannot run on your laptop at all, kubisect
cannot help.

## How it works

It is git bisect for a set of changes instead of a history. [docs/architecture.md](docs/architecture.md)
explains the search, how two failures are compared, and why the answer can be trusted.
The [examples](examples) are thirteen small broken apps and a bigger one, each with the answer
that kubisect should find. `make e2e` solves them all on your machine, which takes 11 to 13
minutes on the laptop from above.

## License

MIT
