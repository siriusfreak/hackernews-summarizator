IMAGE := registry.i.siriusfrk.ru/hackernews-summarizator
TAG   := latest
NS    := hackernews

.PHONY: build push deploy all clean

build:
	docker build --platform linux/amd64 -t $(IMAGE):$(TAG) .

push: build
	docker push $(IMAGE):$(TAG)

# summarizator-secrets comes from 1Password (an item tagged k8s/hackernews,
# synced by home-infrastructure's terraform/stacks/onepassword), so a local
# k8s/secret.yaml is never applied: it would write over the synced Secret, and
# the operator rewrites it only when the item changes, so an edit made in
# 1Password would stay reverted.
MANIFESTS := $(filter-out k8s/secret.yaml,$(wildcard k8s/*.yaml))

deploy:
	kubectl --context microk8s apply -f k8s/namespace.yaml
	kubectl --context microk8s apply $(addprefix -f ,$(MANIFESTS))

all: push deploy

clean:
	kubectl --context microk8s delete namespace $(NS) --ignore-not-found
