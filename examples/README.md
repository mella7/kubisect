# Examples

Each folder has a config that works, one that does not, and in `expect.yaml` what kubisect
should say about them. Try one:

```sh
kubisect fix examples/read-only-filesystem/good.yaml examples/read-only-filesystem/bad.yaml
```

| Example | What went wrong |
|---|---|
| [shop](shop) | 39 differences between staging and prod, and one that matters |
| [cache-and-memory](cache-and-memory) | A bigger cache and a lower memory limit. Each is fine, both together are not |
| [failed-migration](failed-migration) | A Job looks for a file under the wrong name |
| [line-in-a-file](line-in-a-file) | One of the changed lines in `nginx.conf` names a host that does not exist |
| [missing-permission](missing-permission) | A Role lost two verbs, and the app needs both |
| [pod-security](pod-security) | The namespace got strict before the app was ready for it |
| [policy-without-dns](policy-without-dns) | A NetworkPolicy that forgot about DNS |
| [probe-port](probe-port) | The readiness probe asks a port that nobody listens on |
| [read-only-filesystem](read-only-filesystem) | nginx wants to write, and is not allowed to |
| [secret-key](secret-key) | A reference to a key that the Secret does not have |
| [service-selector](service-selector) | Healthy pods that no traffic gets to |
| [slow-start](slow-start) | A liveness probe that does not wait for the app to start |
| [two-causes](two-causes) | One failure that hides another |
| [wrong-answer](wrong-answer) | The app is up and gives wrong answers. Needs `--check` |

`make e2e` runs them all in a real cluster and compares the answers.
