### kubisect: Stopped early, the cause is among 2 of 40 differences.

- `Deployment/web containers[web].env[API_TOKEN].value (hidden-xxxxxx > hidden-xxxxxx)`
- `Deployment/web containers[web].securityContext.readOnlyRootFilesystem ((not set) > true)`

Deployment/web keeps crashing (exit code 1):

```
OSError: [Errno 30] Read-only file system: '/tmp/cache'
```

6 experiments in 1m0s.
