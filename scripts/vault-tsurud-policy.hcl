# Policy of tsurud in the Vault of the integration tests, see install_vault in
# localkube-integration.sh. The vault flows in integration/vault_test.go write
# it again after they take the access away.
path "secret/data/tsuru/*" {
  capabilities = ["create", "read", "update", "delete"]
}

path "secret/metadata/tsuru/*" {
  capabilities = ["read", "delete"]
}
