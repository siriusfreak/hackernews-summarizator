IMAGE := registry.i.siriusfrk.me/hackernews-summarizator
TAG   := latest
NS    := hackernews

.PHONY: build push deploy all

build:
	docker build --platform linux/amd64 -t $(IMAGE):$(TAG) .

push: build
	docker push $(IMAGE):$(TAG)

# summarizator-secrets comes from 1Password (an item tagged k8s/hackernews,
# synced by home-infrastructure's terraform/stacks/onepassword), so a local
# k8s/secret.yaml is never applied: it would write over the synced Secret, and
# the operator rewrites it only when the item changes, so an edit made in
# 1Password would stay reverted.
deploy:
	@echo "Manifests are k8s/hackernews in home-infrastructure: commit there, then Sync in Argo CD."

all: push deploy

