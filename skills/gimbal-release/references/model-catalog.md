# Model catalog refresh

Gimbal reads model families from the version of Agent Harness pinned in
`go.mod`. Agent Harness generates the family pointers and Pi fallback limits.
To pick up new pointers, update the module version and run the model alias
tests. Gimbal applies its own user overrides, workflow defaults and effort
rules. Role defaults and examples use family names such as `sol:high` and
`luna`. Check the rendered `gimbal run` role flags after changing a default.

Gimbal's `just models` reads the models.dev price catalog and regenerates
`internal/observation/model_prices_gen.go`. The daily **Refresh model prices**
workflow runs the same command and can also be dispatched manually. Review
the price changes in its pull request. The workflow obtains
`GIMBAL_PR_CREATION_TOKEN` from the main-only preparation environment's
Doppler `gimbal/stg` configuration so that opening the PR triggers CI.
