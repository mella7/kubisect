### kubisect: The bad config works in the test cluster.

- If the app runs but does the wrong thing, say how to tell with --check 'curl ...'.
- If it breaks only after a while, watch it for longer with --watch 5m.
- If it needs the network outside of the cluster, allow that with --allow-egress.

2 experiments in 21s.

<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`
- replicas set to 1: Deployment/web (was 5)

</details>
