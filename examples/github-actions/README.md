# Deploy from GitHub Actions

`rune-deploy.yml` checks the files in `services/` on every pull request, and deploys them when it's merged to
`main`.

1. From a checkout of this repository, copy both files into yours:

   ```bash
   mkdir -p <your-repo>/.github/workflows <your-repo>/services
   cp examples/github-actions/rune-deploy.yml <your-repo>/.github/workflows/
   cp examples/github-actions/services/example-app.yaml <your-repo>/services/
   ```

2. Create a token that can only deploy to one namespace:

   ```bash
   rune admin service create ci --namespace default --permissions cast --ttl 2160h --out-file ci.token
   ```

3. In your repository's folder, save the token and your server's address:

   ```bash
   gh secret set RUNE_TOKEN < ci.token
   gh variable set RUNED_HOST --body "grpcs://runed.example.com:7863"
   rm ci.token
   ```

   The server needs [TLS](https://docs.runestack.io/operations/security#tls): without it, the token
   crosses the network unencrypted.

[Deploy from GitHub Actions](https://docs.runestack.io/guides/ci-deployments/) covers self-signed
certificates, several environments, and dry runs.
