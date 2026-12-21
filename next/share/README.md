# Temporary visual links

Use a dedicated `workers.dev` origin, separate from Dyna and its cookies. From this directory, run `wrangler deploy` with a Cloudflare account that can deploy Workers and SQLite-backed Durable Objects. The migration creates the storage binding. The Worker refuses management requests until you set `SHARE_TOKEN`.

Generate a random bearer token on the engine host and keep it outside the repository, box mounts and shared folders. For example, with a fresh path:

```sh
umask 077
openssl rand -hex 32 > ~/.config/dyna-next/share-token
wrangler secret put SHARE_TOKEN < ~/.config/dyna-next/share-token
```

Set `DYNA_SHARE_URL` to the deployed HTTPS origin and `DYNA_SHARE_TOKEN_FILE` to the absolute token path in the engine service environment. Restart the engine. Only owner requests with admin access can look up, create or revoke a link. The browser never needs the Worker secret. To rotate it, replace the Worker secret and file together. Links survive rotation.

Open the link icon on a visual or HTML attachment and choose a lifetime. Identical source shares one active link across devices. Reopen the same visual to copy or revoke it. Publishing sends the original HTML with Dyna’s standalone visual bootstrap, not the conversation or current interactive state. The page runs scripts in an opaque sandbox and can load external resources. Anyone with the URL can see the source, including embedded data. Private Dyna resources and replies to the chat are unavailable.

Every view checks the capability and expiry against the same Durable Object. An alarm deletes expired data. Revoking deletes it immediately, and republishing issues a new URL. Neither action can withdraw copies or close an already open page.

Run `node --test worker.test.mjs` and, from `next`, `go test ./engine/api -run TestVisualShare`. After deployment, check a new link in a signed-out browser, revoke it, then reload that tab and expect HTTP 404.
