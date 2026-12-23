### kubisect: 1 of 4 differences breaks the app.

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
| Keep the filesystem read-only, but make /tmp writable | works | 6 | same |
| Remove containers[web].securityContext.readOnlyRootFilesystem | works | 2 | Deployment/web: container web can write to its whole filesystem |
| Run web as user 10001 | fails: Deployment/web keeps crashing (exit code 1) | 1 | same |
| Run web privileged | not tried: Deployment/web: container web is privileged | 1 | same |

Best fix:

```diff
--- Deployment/web
+++ Deployment/web
@@ -14,3 +14,9 @@
         name: web
         securityContext:
           readOnlyRootFilesystem: true
+        volumeMounts:
+        - mountPath: /tmp
+          name: tmp
+      volumes:
+      - emptyDir: {}
+        name: tmp
```

Shown in a real cluster: the good config with only this change breaks, and the bad config without this change works.
11 experiments in 1m32s. Suspects: 2 > 1.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`
- replicas set to 1: Deployment/web (was 5)

</details>
