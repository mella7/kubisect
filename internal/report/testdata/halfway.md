### kubisect: 1 of 4 differences breaks the app. Stopped before all fixes were tested.

**`Deployment/web containers[web].securityContext.readOnlyRootFilesystem`**

```diff
- (not set)
+ true
```

Deployment/web keeps crashing (exit code 1):

```
OSError: [Errno 30] Read-only file system: '/tmp/cache'
```

| Fix | Result | Lines | Security |
|---|---|---|---|
| Run web as user 10001 | fails: Deployment/web keeps crashing (exit code 1) | 1 | same |

Shown in a real cluster: the good config with only this change breaks, and the bad config without this change works.
11 experiments in 1m32s. Suspects: 2 > 1.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`
- replicas set to 1: Deployment/web (was 5)

</details>
