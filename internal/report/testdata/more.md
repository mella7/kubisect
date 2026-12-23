### kubisect: Stopped with 1 cause found, and there is more.

**`Deployment/web containers[web].securityContext.readOnlyRootFilesystem`**

```diff
- (not set)
+ true
```

Deployment/web keeps crashing (exit code 1):

```
OSError: [Errno 30] Read-only file system: '/tmp/cache'
```

Still wrong, even without the causes above:

Deployment/web never becomes ready:

```
Readiness probe failed: 500 for hidden-xxxxxx
```

11 experiments in 1m32s. Suspects: 2 > 1.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`
- replicas set to 1: Deployment/web (was 5)

</details>
