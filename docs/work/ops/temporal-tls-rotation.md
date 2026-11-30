# Temporal TLS rotation

The Temporal TLS CA, leaf private keys, and `temporal-tls-certs` Secret are generated and stored outside Git. The files under `deploy/aliyun/temporal/certs/` are local runtime material; only `*.cnf` extension templates are tracked.

## Security status

The CA, server key, and client key that were previously committed must be treated as compromised. Removing them from the current tree does not remove them from Git history and is not a substitute for rotation.

## Rotation procedure

1. Use an approved admin workstation and an empty local directory. Do not paste private keys into shell arguments, tickets, chat, or logs.
2. Generate a new CA and new server/client leaf certificates with the DNS name `temporal-server.work-staging.svc.cluster.local`. Keep the CA key offline; mount only the CA certificate, leaf certificates, and leaf keys into Kubernetes.
3. Verify the chain and key pairs before any cluster write:
   - `openssl verify -CAfile ca-cert.pem server-cert.pem client-cert.pem`
   - Compare the public keys derived from each certificate and private key.
4. With separate production-write authorization, replace the `work-staging/temporal-tls-certs` Secret. Create it from files through stdin rather than committing or embedding YAML:

   ```bash
   kubectl -n work-staging create secret generic temporal-tls-certs \
     --from-file=ca-cert.pem=ca-cert.pem \
     --from-file=server-cert.pem=server-cert.pem \
     --from-file=server-key.pem=server-key.pem \
     --from-file=client-cert.pem=client-cert.pem \
     --from-file=client-key.pem=client-key.pem \
     --dry-run=client -o yaml | kubectl apply -f -
   ```

5. Restart the Temporal server and worker Deployments so the new Secret is mounted. Confirm the old certificates are no longer presented.
6. Run the Temporal integration/E2E checks and a real workflow smoke test. Confirm both server TLS and worker client TLS succeed.
7. Remove the old CA and leaf material from all admin and runtime locations after the new chain is proven. Record certificate fingerprints and the rotation ticket in the change record.

## Repository safeguards

- `.gitignore` excludes generated Temporal certificate material and the rendered Secret while retaining the extension templates.
- Deployment manifests expect the Secret to exist and contain no certificate bytes.
- Any future exception must be reviewed as a secret-handling change; private keys must not be added back to the repository.
