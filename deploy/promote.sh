#!/usr/bin/env bash
set -euo pipefail
[[ "$TARGET" == staging || "$TARGET" == production ]]
[[ "$DIGEST" =~ ^sha256:[a-f0-9]{64}$ ]]
if [[ "$TARGET" == staging ]]; then
  head=$(git ls-remote --exit-code origin refs/heads/main | cut -f1)
  [[ "$head" == "$GITHUB_SHA" ]] || exit 0
fi
branch=gitops-$TARGET
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cp -R deploy/base "deploy/$TARGET" "$dir/"
sed "s/newTag: local-ci/digest: $DIGEST/" "deploy/$TARGET/kustomization.yaml" >"$dir/$TARGET/kustomization.yaml"
kubectl kustomize "$dir/$TARGET" >"$dir/aura.yaml"
grep -Fq "image: $IMAGE@$DIGEST" "$dir/aura.yaml"
parent=()
if [[ -n $(git ls-remote origin "refs/heads/$branch") ]]; then
  git fetch --depth=1 origin "refs/heads/$branch"
  parent=(-p "$(git rev-parse FETCH_HEAD)")
fi
git config user.name github-actions
git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
blob=$(git hash-object -w "$dir/aura.yaml")
tree=$(printf '100644 blob %s\taura.yaml\n' "$blob" | git mktree)
commit=$(git commit-tree "$tree" ${parent[@]+"${parent[@]}"} -m "Deploy $GITHUB_SHA to $TARGET")
git push origin "$commit:refs/heads/$branch"
