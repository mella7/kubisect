### kubisect: Stopped early with 1 cause found, the next one is among 1 of 4 differences.

- `Deployment/web containers[web].env[API_TOKEN].value (hidden-xxxxxx > hidden-xxxxxx)`

**`Deployment/web containers[web].securityContext.readOnlyRootFilesystem`**

```diff
- (not set)
+ true
```

Deployment/web keeps crashing (exit code 1):

```
OSError: [Errno 30] Read-only file system: '/tmp/cache'
```

11 experiments in 1m32s. Suspects: 2 > 1.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- replicas set to 1: Deployment/web (was 5)

</details>
