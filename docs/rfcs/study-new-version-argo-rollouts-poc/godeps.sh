#!/bin/bash
# PoC test 8: cost of the typed Argo Rollouts Go client in tsuru. Works on a copy of REF (default origin/main).
# Output on 2027-01-02: results/08-go-deps.txt
set -euo pipefail
REF=${REF:-origin/main}
REPO=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
W=$(mktemp -d)/godeps
mkdir -p "$W"
git -C "$REPO" archive "$REF" | tar -x -C "$W"
cd "$W"
go list -m all | sort >"$W.before"
cp go.mod "$W.go.mod.before"
go build -o "$W.tsurud.before" ./cmd/tsurud

cat >provision/kubernetes/argo_rollouts_poc.go <<'EOF'
package kubernetes

import (
	rolloutsv1alpha1 "github.com/argoproj/argo-rollouts/pkg/apis/rollouts/v1alpha1"
	rolloutsclient "github.com/argoproj/argo-rollouts/pkg/client/clientset/versioned"
	"k8s.io/client-go/rest"
)

// PoC only: make the linker keep the typed Rollout client.
var _ = func(c *rest.Config) (*rolloutsv1alpha1.Rollout, error) {
	cs, err := rolloutsclient.NewForConfig(c)
	if err != nil {
		return nil, err
	}
	_ = cs
	return &rolloutsv1alpha1.Rollout{}, nil
}
EOF
go get github.com/argoproj/argo-rollouts@v1.11.0
# argo-rollouts requires k8s.io/kubelet v0.0.0 and fixes it with a replace that consumers do not inherit
go mod edit -replace k8s.io/kubelet=k8s.io/kubelet@$(go list -m -f '{{.Version}}' k8s.io/client-go)
go mod tidy
go list -m all | sort >"$W.after"
go build -o "$W.tsurud.after" ./cmd/tsurud

echo "modules before: $(wc -l <"$W.before")  after: $(wc -l <"$W.after")  new: $(comm -13 <(cut -d' ' -f1 "$W.before") <(cut -d' ' -f1 "$W.after") | wc -l)"
echo "--- k8s.io and key version changes (before -> after):"
join <(sort "$W.before") <(sort "$W.after") 2>/dev/null | awk '$2!=$3' | grep -E "^(k8s.io|sigs.k8s.io|google.golang.org|github.com/prometheus|golang.org/x)" || true
echo "--- go.mod diff stat:"
diff "$W.go.mod.before" go.mod | grep -c '^[<>]' || true
diff "$W.go.mod.before" go.mod | grep '^>' | head -40 || true
echo "--- tsurud binary size (bytes): before $(stat -f%z "$W.tsurud.before") after $(stat -f%z "$W.tsurud.after")"
