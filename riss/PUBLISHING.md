# Publishing

Riss publishes `model`, `runtime`, `compiler`, `spring` and `mcp` under `no.beint.riss`. `example` is not published.

1. Set `version` in `smie.toml` and merge to `main`.
2. Tag that commit `v<version>` and push the tag.

GitHub Actions runs `smie publish`, which checks that the tag matches the version, tests, signs and publishes that commit.
No local Maven credentials are needed. The credentials are in the repository's `maven-central` environment:
`MAVEN_CENTRAL_USERNAME`, `MAVEN_CENTRAL_PASSWORD`, `SIGNING_IN_MEMORY_KEY` and `SIGNING_IN_MEMORY_KEY_PASSWORD`. Create a user
token at <https://central.sonatype.com/usertoken>.
