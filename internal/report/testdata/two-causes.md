### kubisect: 3 of 4 differences break the app, for 2 separate reasons.

#### Cause 1

**`Deployment/web containers[web].securityContext.readOnlyRootFilesystem`**

```diff
- (not set)
+ true
```

Deployment/web keeps crashing (exit code 1):

```
OSError: [Errno 30] Read-only file system: '/tmp/cache'
```

#### Cause 2

**`Deployment/web containers[web].env[API_TOKEN].value`**

```diff
- hidden-xxxxxx
+ hidden-xxxxxx
```

**`Deployment/web containers[web].securityContext.readOnlyRootFilesystem`**

```diff
- (not set)
+ true
```

Only together: leave one out, and this failure does not happen.

Deployment/web never becomes ready:

```
Readiness probe failed: 500 for hidden-xxxxxx
```

Shown in a real cluster: the bad config with any one of them left breaks, and the bad config without all of them works.
11 experiments in 1m32s.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`
- replicas set to 1: Deployment/web (was 5)

</details>
