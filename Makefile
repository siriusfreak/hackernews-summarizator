IMAGE := registry.i.siriusfrk.ru/hackernews-summarizator
TAG   := latest
NS    := hackernews

.PHONY: build push deploy all clean

build:
	docker build --platform linux/amd64 -t $(IMAGE):$(TAG) .

push: build
	docker push $(IMAGE):$(TAG)

deploy:
	kubectl --context microk8s apply -f k8s/namespace.yaml
	kubectl --context microk8s apply -f k8s/

all: push deploy

clean:
	kubectl --context microk8s delete namespace $(NS) --ignore-not-found
