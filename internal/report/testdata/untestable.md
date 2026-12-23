### kubisect: The 2 differences cannot be tested in a one-node cluster.


<details><summary>What the test cluster cannot tell</summary>

- not tested: `Deployment/web spec.replicas (1 > 5)`
- not tested: `HorizontalPodAutoscaler/web (only in the bad config)`

</details>
