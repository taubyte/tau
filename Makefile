GOMEMLIMIT ?= 4GiB
FLAGS ?=

# EVERY go test HERE RUNS ITS BINARIES THROUGH LEAKCHECK, which gives each
# package's binary a TMPDIR of its own and fails the package if the binary
# leaves a peer's repository or a cloud behind (scripts/leakcheck). A target
# whose binaries run as root puts it ahead of AS_ROOT, as one -exec.
LEAKCHECK := $(CURDIR)/scripts/leakcheck

# ONE DREAMING PACKAGE IS A MULTI-NODE CLOUD, so this is a share of the
# MACHINE and not a fixed number. It was 4, which on a four-core box runs four
# clouds against four cores: the raft and crdt tests there do not fail an
# assertion, they MISS A DEADLINE -- a group that never finishes forming, a
# rebroadcast that never lands inside its window -- and that reads as a bug in
# the code rather than as a box with no headroom.
#
# MEASURED on a four-core box: at -p 2 the ledger test hung past the 30m
# timeout against a ~100s norm and the crdt kv test missed its 60s window;
# both pass 3/3 isolated, and the whole suite is green at -p 1. A quarter of
# the cores reproduces that -- 1 on four cores, 2 on eight -- and never less
# than one.
DREAM_P ?= $(shell n=$$(nproc 2>/dev/null || echo 4); p=$$((n / 4)); [ $$p -lt 1 ] && p=1; echo $$p)

# Tagged sweeps discover their packages instead of sweeping ./... so they only
# build and run the packages that actually carry tagged tests. Scoped to the
# community tree — the ee/ submodule's dreaming tests run under
# `make test-ee-dreaming`.
#
# Dot-directories are excluded because tooling keeps git worktrees there —
# checkouts of this repo nested inside it. `go test ./...` skips them (own
# go.mod), but this glob does not, and including them both fails their packages
# outright and runs every dreaming test twice under -p, colliding on the fixed
# ports the fixtures bind.
#
# Files tagged `dreaming && ee` are dropped as well: a package whose dreaming
# tests are all tagged that way has nothing to build in this sweep, and listing
# it fails the package outright rather than skipping it.
DREAM_PKGS = $(shell grep -rl --include='*_test.go' '//go:build dreaming' . | xargs grep -L '//go:build dreaming && ee' | sed 's|^\./||' | grep -vE '^(ee/|tools/tau/|\.)' | xargs -n1 dirname | sort -u | sed 's|^|./|')

.PHONY: test test-cli test-acme test-acme-live test-dreaming test-dream-faults test-raft test-starved test-faults test-docker test-containerd test-service test-build test-corpus test-external-databases forge-images test-forges test-containers cover-containers cover-containers-unit cover-containers-docker cover-containers-root cover-containers-rootless cover-containers-report test-taucorder test-race test-all bench bench-tcc proto-v2 proto-v2-check vault-helper

# THE TIMEOUT IS EXPLICIT BECAUSE THE DEFAULT IS A GUESS ABOUT THE MACHINE.
# go test allows a package 10 minutes unless told otherwise, and pkg/kvdb spends
# six of them on go-datastore's own conformance suite — SubtestCombinations
# enumerates query permutations, and it is third-party coverage worth having.
# Six minutes of a ten-minute budget is not headroom: on a slower box that suite
# runs past the default and the gate reports a timeout for a package that was
# only going to finish later. The tagged suites below already say a number; the
# untagged ones inherited the guess, so they say one now too.
# ee/ shares this module but is ported separately, so the community sweep
# lists its packages instead of taking ./... whole.
TAU_PKGS = $(shell go list -e ./... 2>/dev/null | grep -v '/ee/')

test:
	go test -exec $(LEAKCHECK) -timeout 20m $(FLAGS) $(TAU_PKGS)

# bench is the request path's benchmarks, with allocations, COUNT times each so two
# runs compare under benchstat: a gateway request, placement's route, the worker's
# resolve and invoke over p2p, the invoke pool, and a wasm component's cold start
# and warm call, then the whole path in a dream cloud, which is what they add up
# to. BENCH= narrows it, e.g. BENCH=StartCold.
BENCH_PKGS = ./services/gateway/ ./services/manifests/ ./pkg/rendezvous/ ./services/worker/ ./pkg/invoke/ ./pkg/invoke/wasm/ ./services/dns/ ./pkg/proto/codec/
COUNT ?= 5
bench:
	go test -run '^$$' -bench '$(if $(BENCH),$(BENCH),.)' -benchmem -count=$(COUNT) -timeout 60m $(FLAGS) $(BENCH_PKGS)
	GOMEMLIMIT=$(GOMEMLIMIT) go test -exec $(AS_ROOT) -tags dreaming -run '^$$' -bench '$(if $(BENCH),$(BENCH),.)' -benchmem -count=$(COUNT) -timeout 60m $(FLAGS) ./instance/dream/

# bench-tcc is the compile's benchmarks the same way: the explorer's keystroke, a
# node's first read of a project, and the checks each runs.
BENCH_TCC_PKGS = ./pkg/tcc/taubyte/v2/wasm/result/ ./pkg/specs/
bench-tcc:
	go test -run '^$$' -bench '$(if $(BENCH),$(BENCH),.)' -benchmem -count=$(COUNT) -timeout 60m $(FLAGS) $(BENCH_TCC_PKGS)

# test-race is test under the race detector, plus pkg/raft's integration tag:
# two raft races of 2026-10-24 failed nothing until a -race run read them.
test-race:
	go test -race -exec $(LEAKCHECK) -timeout 60m $(FLAGS) $(TAU_PKGS)
	GOMEMLIMIT=$(GOMEMLIMIT) go test -race -exec $(LEAKCHECK) -tags raft_integration -p 1 -timeout 60m $(FLAGS) ./pkg/raft/...

# test-cli tests the developer CLI, which is its own module (tools/tau, so the
# root module never imports it and `./...` here never sweeps it in): its unit
# tests, then the end-to-end run against a dream fleet (tag dreaming, which is
# why DREAM_PKGS leaves tools/tau/ out — the root module cannot build it). The
# corpus is test-corpus's, a target of its own.
test-cli:
	cd tools/tau && go vet ./... && go test -exec $(LEAKCHECK) -timeout 10m $(FLAGS) ./...
	cd tools/tau && GOMEMLIMIT=$(GOMEMLIMIT) go test -exec $(LEAKCHECK) -tags dreaming -timeout 20m $(FLAGS) ./e2e/

# test-corpus has a cloud that builds in containers build every project under
# instance/dream/projects twice, the commit `tau ci run` follows on its forge and the
# folder a dream project is linked to, and has `tau build` plan the same recipes
# on this machine, once with its services
# on two nodes and once with each service on a node of its own, and follows a live
# build that holds in one, so it needs a
# docker daemon and, for the cloud's restricted build egress, root. The first
# run on a machine builds the toolchain image the corpus names. RUN= replaces
# the -run filter, e.g. RUN='^TestEveryCorpusProjectBuildsBothWays$$/^starter$$' (dollars doubled for make).
test-corpus:
	cd tools/tau && GOMEMLIMIT=$(GOMEMLIMIT) go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags 'dreaming docker_integration' -timeout 150m -v $(FLAGS) -run '$(if $(RUN),$(RUN),^(TestEveryCorpusProjectBuildsBothWays|TestEveryCorpusProjectRunsWithEachServiceOnItsOwnNode|TestTheDomainCorpusBuildsBothWays|TestTauCIRunFollowsALiveBuild)$$)' ./e2e/

# test-dreaming runs every dreaming package. instance/dream's clouds build what they
# deploy, as any cloud does, in containers behind the cloud's restricted build
# egress, so it needs a docker daemon and root, and its builds take it past the
# others' timeout.
DREAMING_TEST = GOMEMLIMIT=$(GOMEMLIMIT) go test -exec $(LEAKCHECK) -tags dreaming -p $(DREAM_P) -timeout 30m $(FLAGS) $(filter-out ./instance/dream,$(DREAM_PKGS))
DREAM_TIMEOUT ?= 60m
DREAM_TEST = GOMEMLIMIT=$(GOMEMLIMIT) go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags dreaming -timeout $(DREAM_TIMEOUT) $(FLAGS) ./instance/dream

test-dreaming:
	$(DREAMING_TEST)
	$(DREAM_TEST)

# test-dream-faults runs test-dreaming's suites once under each fault profile of
# p2p/peer/faults.go but reliable. Dream's nodes are real libp2p hosts, which
# p2p/mesh puts under the profile TAU_FAULTS names; the mock networks a test makes
# meet it through peertest. Each profile runs with a seed of its own, printed
# before it starts and again by every cloud: setting TAU_FAULTS and TAU_FAULTS_SEED
# to that pair replays it. Every profile runs, and the target fails if any failed.
# DREAM_FAULTS= names fewer profiles; TAU_FAULTS_SEED= one seed for all of them.
# A build whose builder the network lost runs again only once its claim lapses
# (instance/dream's dreamBuildTimeout), so instance/dream gets longer here.
DREAM_FAULTS ?= lossy slow reordering duplicating partitioned
test-dream-faults: DREAM_TIMEOUT = 120m
test-dream-faults:
	@failed=""; for profile in $(DREAM_FAULTS); do \
		seed=$${TAU_FAULTS_SEED:-$$(od -An -N8 -tu8 /dev/urandom | tr -d ' ')}; \
		echo "=== test-dream-faults: TAU_FAULTS=$$profile TAU_FAULTS_SEED=$$seed"; \
		TAU_FAULTS=$$profile TAU_FAULTS_SEED=$$seed $(DREAMING_TEST) -count=1 || failed="$$failed $$profile"; \
		TAU_FAULTS=$$profile TAU_FAULTS_SEED=$$seed $(DREAM_TEST) -count=1 || failed="$$failed $$profile"; \
	done; \
	if [ -n "$$failed" ]; then echo "=== test-dream-faults: failed under$$failed"; exit 1; fi

test-raft:
	GOMEMLIMIT=$(GOMEMLIMIT) go test -exec $(LEAKCHECK) -tags raft_integration -p 1 -timeout 20m $(FLAGS) ./pkg/raft/...

# test-starved runs the packages whose tests lean on real time with the CPU taken
# away: each test binary runs under scripts/cap in a slice of its own whose quota is
# STARVED_CPU, with STARVED_PROCS threads, more than the quota feeds. A quota stalls
# every thread at once for longer than a lease or a heartbeat, which fewer cores or a
# pinned core does not, and that is how the failures a loaded gate found and an idle
# box never did were reproduced by hand. One package at a time, so the quota is its
# own.
STARVED_PKGS ?= ./pkg/raft/ ./pkg/protocolcache/ ./p2p/peer/ ./p2p/discovery/ ./services/registry/ ./services/registry/client/ ./services/placement/ ./services/placement/client/ ./services/worker/ ./services/worker/client/ ./services/manifests/client/ ./services/vault/ ./services/plm/jobs/ ./services/primitives/
STARVED_CPU ?= 50%
STARVED_PROCS ?= 8
test-starved:
	go test -exec 'env GOMAXPROCS=$(STARVED_PROCS) TAU_CAP_SLICE=tau-starved.slice TAU_CAP_CPU=$(STARVED_CPU) TAU_CAP_CLASS=small $(CURDIR)/scripts/cap -- $(LEAKCHECK)' -p 1 -timeout 60m $(FLAGS) $(STARVED_PKGS)

# test-faults runs every package whose tests build a mock network (peertest.Net)
# under each fault profile in FAULT_PROFILES, once for each seed in FAULT_SEEDS and
# once for a seed drawn for the run. It prints the profile and seed before each pass
# and the passes that failed at the end; a failing test logs the same pair, and
# setting TAU_FAULTS and TAU_FAULTS_SEED to it replays its faults. reliable plans no
# fault, so make test is its run.
FAULT_PKGS = $(shell go list -e -test -f '{{.ImportPath}} {{join .Deps " "}}' $(TAU_PKGS) 2>/dev/null | awk '$$1 ~ /\.test$$/ && / github\.com\/taubyte\/tau\/p2p\/peer\/peertest( |$$)/ { sub(/\.test$$/, "", $$1); print $$1 }')
FAULT_PROFILES ?= lossy slow reordering duplicating partitioned
FAULT_SEEDS ?= 1 2
test-faults:
	@seeds="$(FAULT_SEEDS) $$(od -An -N8 -tu8 /dev/urandom | tr -d ' ')"; failed=; \
	for profile in $(FAULT_PROFILES); do for seed in $$seeds; do \
		echo "test-faults: TAU_FAULTS=$$profile TAU_FAULTS_SEED=$$seed"; \
		TAU_FAULTS=$$profile TAU_FAULTS_SEED=$$seed go test -exec $(LEAKCHECK) -timeout 20m $(FLAGS) $(FAULT_PKGS) || failed="$$failed TAU_FAULTS=$$profile/TAU_FAULTS_SEED=$$seed"; \
	done; done; \
	if [ -n "$$failed" ]; then echo "test-faults: failed under$$failed"; exit 1; fi

# Container backend integration suites. Both drive the same conformance suite
# (pkg/containers/backends/conformance), which is what keeps docker and
# containerd interchangeable. They are kept out of `test`/`test-all` because
# they need a live runtime; the untagged tests under ./pkg/containers/... run
# with no daemon at all.
#
# test-docker needs a running docker daemon.
# test-containerd needs either a reachable /run/containerd/containerd.sock or
# containerd + rootlesskit on PATH (plus subuid/subgid entries) for rootless.
test-docker:
	go test -exec $(LEAKCHECK) -tags docker_integration -run '_Integration$$' -p 1 -timeout 15m $(FLAGS) ./pkg/containers/...

# Run as root when the user is root or has passwordless sudo, skipped otherwise:
# the system containerd socket is root's (scripts/as-root).
test-containerd:
	go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags containerd_integration -run '_Integration$$' -p 1 -timeout 20m $(FLAGS) ./pkg/containers/...

# cover-containers measures pkg/containers, its two backends and the conformance
# suite they share the only way that means anything for daemon-backed code: every
# pass that reaches them, each with -coverpkg across all four, merged. A pass that cannot run here leaves no
# profile and is left out of the merge, so the passes can also be run one at a
# time on different machines into one COVER_DIR and merged with
# cover-containers-report:
#
#   unit                untagged, no daemon
#   docker              the docker suites as the user
#   root                everything as root (scripts/as-root): the firewall
#                       paths, the system containerd, and the unit tests'
#                       root-only branches
#   rootless            the containerd suite as the user, which starts a
#                       rootless daemon; needs containerd, rootlesskit and
#                       slirp4netns or pasta, and a system socket the user
#                       cannot reach
CONTAINERS_COVERPKG := ./pkg/containers,./pkg/containers/backends/containerd,./pkg/containers/backends/docker,./pkg/containers/backends/conformance
# Not under TMPDIR: scripts/cap gives each run a TMPDIR of its own and removes
# it once the run is over, and the passes of one report may be separate runs.
COVER_DIR ?= /tmp/tau-containers-cover
CONTAINERS_COVER = go test -exec $(LEAKCHECK) -coverpkg=$(CONTAINERS_COVERPKG) -p 1 -count=1 -timeout 30m $(FLAGS)

cover-containers: cover-containers-unit cover-containers-docker cover-containers-root cover-containers-rootless cover-containers-report

cover-containers-unit:
	mkdir -p $(COVER_DIR) && $(CONTAINERS_COVER) -coverprofile=$(COVER_DIR)/unit.out ./pkg/containers/...

cover-containers-docker:
	mkdir -p $(COVER_DIR) && $(CONTAINERS_COVER) -tags docker_integration -run '_Integration$$' -coverprofile=$(COVER_DIR)/docker.out ./pkg/containers/...

cover-containers-root:
	mkdir -p $(COVER_DIR) && $(CONTAINERS_COVER) -exec '$(LEAKCHECK) $(AS_ROOT)' -tags 'docker_integration containerd_integration' -coverprofile=$(COVER_DIR)/root.out ./pkg/containers/...

cover-containers-rootless:
	mkdir -p $(COVER_DIR) && $(CONTAINERS_COVER) -tags containerd_integration -run '_Integration$$' -coverprofile=$(COVER_DIR)/rootless.out ./pkg/containers/backends/containerd/

cover-containers-report:
	scripts/cover-merge $(COVER_DIR)/*.out

test-containers: test-docker test-containerd test-service test-build test-external-databases

# test-service runs a real service end to end: a corpus project
# compiled, published, routed by the gateway and served by a container the
# container tier started on docker, the same container reached over raw TCP
# through proxies its authorizer guards, and an image the cloud built from a
# Dockerfile, kept in the registry and loaded by the worker. It needs a docker daemon AND CAP_NET_ADMIN,
# because the tier always restricts egress and the backend refuses to create a
# container it cannot firewall. So the binary is BUILT as the user and only the
# binary runs as root -- nothing root-owned lands in the Go cache. Without root
# or passwordless sudo it SKIPS and says so; with them and no daemon it fails.
#
# AS_ROOT runs a test binary with root or skips it (scripts/as-root).
AS_ROOT := $(CURDIR)/scripts/as-root

# test-acme issues real certificates from pebble, Let's Encrypt's test CA, run
# in process: the issuer against it by HTTP-01 and DNS-01, nodes ordering a
# service's name, a generated name and the zone's wildcard into the cm
# store and reading them back, and a node's https listeners presenting them.
# It needs nothing installed, so make test runs it too.
test-acme:
	go test -exec $(LEAKCHECK) -count=1 -v -timeout 10m ./pkg/certificate/acme/ ./services/cm/ && go test -exec $(LEAKCHECK) -count=1 -v -timeout 10m -run '^(TestAGeneratedNameIsIssuedByACMEAndServedOverTLS|TestTheZoneIsProvedByDNS01AndItsWildcardAnswersEveryService)$$' ./instance/boot/

# test-acme-live issues from pebble in a container, a CA tau does not share a
# process with, whose resolver is bind9 finding the cloud's zone by real NS and
# glue in a bind9 parent for example.test: DNS-01 for a generated name and the
# wildcard, HTTP-01 through the gateway, then TLS against the gateway and the
# build frontend verified to pebble's root. A delegation names port 53, so the
# node's dns needs root; containers are host-networked, at pinned images.
test-acme-live:
	go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags docker_integration -count=1 -v -timeout 10m -run '^(TestARealCAIssuesThroughARealDelegation|TestTheLeftoverSweepTakesTheAnonymousVolumes)$$' ./instance/boot/

test-service:
	go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags 'dreaming docker_integration' -count=1 -v -timeout 15m -run '^(TestAServiceAnswersThroughTheGateway|TestAServiceBuiltFromADockerfileAnswersThroughTheGateway|TestAContainerWorkerRunsToCompletionPerInvocation|TestAContainerWorkerReadsItsSecretThroughTheHelper|TestAChannelServedByAContainerDeliversToItsNamedPort|TestAProxysAuthorizerDecidesWhichConnectionIsCarried)$$' ./instance/dream/

# test-build runs the build service's builds in real containers, for the same
# reason and under the same privilege as test-service: a build runs a
# stranger's commands, and the engine will not start one it cannot firewall.

test-build:
	go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags docker_integration -count=1 -v -timeout 15m -run '^TestARealBuild' ./services/builder/artifact/

# test-external-databases deploys projects/with/database/{postgres,mysql}/sql and
# projects/with/stream/kafka against real servers the test starts in docker. The
# cloud builds each project, behind the restricted build egress, so it needs a
# docker daemon and root.
test-external-databases:
	go test -exec '$(LEAKCHECK) $(AS_ROOT)' -tags 'dreaming docker_integration' -run '^TestAnExternal' -count=1 -timeout 15m $(FLAGS) ./instance/dream/

# test-forges runs the forge drivers against real servers in docker: Gitea and
# Forgejo for the gitea driver, GitLab CE for the gitlab driver, at the images
# pinned in services/forge/live. Each walks one repository through identity,
# access, membership, create, list, a deploy key, a hook, a real push whose
# signed delivery pkg/clients/git verifies, and a clone with the deploy key. It needs
# a docker daemon and no sudo; GitLab alone takes minutes to boot.
test-forges: forge-images
	go test -exec $(LEAKCHECK) -tags docker_integration -run '^TestAReal' -count=1 -v -p 1 -timeout 30m $(FLAGS) ./services/forge/live/

# forge-images pulls every image test-forges starts, before its timed suite.
# A pull is bound by the network, not the machine: a cold GitLab is 1.7 GiB,
# half an hour on a host that downloads at 1 MB/s, and inside the suite's 30
# minutes it timed the suite out while no forge was slow. Pulled first, a cold
# cache costs the gate the download and never a forge's time; a pull that fails
# fails here, naming its image, before any forge starts. The two hours are the
# 2.7 GiB of images at under 400 KB/s.
forge-images:
	go test -exec $(LEAKCHECK) -tags docker_integration -run '^TestPullEveryForgeImage$$' -count=1 -v -timeout 2h ./services/forge/live/

# test-taucorder runs tools/taucorder, which is its own module (the root never
# imports it, so `make test` does not sweep it). It includes the end-to-end
# test against a instance/dream fleet, and prints coverage over the whole module so
# the e2e run counts toward the code it exercises.
TAUCORDER_COVER ?= $${TMPDIR:-/tmp}/taucorder.cover
test-taucorder:
	cd tools/taucorder && GOMEMLIMIT=$(GOMEMLIMIT) go test -exec $(LEAKCHECK) -timeout 20m -coverpkg=./... -coverprofile=$(TAUCORDER_COVER) $(FLAGS) ./... && go tool cover -func=$(TAUCORDER_COVER) | tail -1

test-all: test test-dreaming test-raft

# Regenerate v2's inter-service RPC stubs (protoc-gen-go + protoc-gen-connect-go,
# both pinned in pkg/proto/buf.gen.yaml) from pkg/proto. Requires buf,
# protoc-gen-go and protoc-gen-connect-go on PATH at those pinned versions.
# `go test ./pkg/proto/...` (already part of `test` above) fails if the
# committed gen/ output drifts from this; run it directly with proto-v2-check.
#
# `buf generate` hard-errors on a module with zero .proto files ("had no
# .proto files") — and a fresh clone hits exactly that until a service's
# first .proto lands, since this tree ships tooling only (see the commit
# that added it). tools/protogen.Check already treats "no sources" as its
# own case rather than shelling out to buf (pkg/proto/drift_test.go
# passes today, at zero files, for the same reason); this target mirrors
# that same scan (any *.proto below pkg/proto, excluding gen/ wherever
# it appears, not just at the top) so `make proto-v2` degrades the same way
# instead of failing the build for having nothing to do yet.
proto-v2:
	@if find pkg/proto \( -name gen -type d \) -prune -o -name '*.proto' -print | grep -q .; then \
		cd pkg/proto && buf generate; \
	else \
		echo "pkg/proto: no .proto sources yet — nothing to generate"; \
	fi
	cd pkg/kvdb/pb && buf generate

proto-v2-check:
	go test -exec $(LEAKCHECK) $(FLAGS) ./tools/protogen/... ./pkg/proto/...

# The secret helper a build or a container runs at /.taubyte/secret (pkg/vault). Its
# binaries are committed and embedded, so only an edit to secret.zig needs this. Zig is
# pinned because its standard library changes between releases.
ZIG ?= zig
VAULT_HELPER_OUT ?= pkg/vault/helper
vault-helper:
	@$(ZIG) version | grep -qx 0.14.1 || { echo "vault-helper: needs zig 0.14.1, $(ZIG) is $$($(ZIG) version)"; exit 1; }
	cache=$$(mktemp -d) && for a in x86_64 aarch64; do \
		$(ZIG) build-exe pkg/vault/helper/secret.zig -O ReleaseSmall -fstrip -fsingle-threaded \
			-target $$a-linux-musl --cache-dir $$cache -femit-bin=$(VAULT_HELPER_OUT)/secret-$$a || exit 1; \
		rm -f $(VAULT_HELPER_OUT)/secret-$$a.o; \
	done; rm -rf $$cache

# Enterprise-build targets live in the ee submodule and are pulled in when it's
# checked out (a no-op for an OSS-only tree). Run `make help-ee` for the list.
-include ee/Makefile
