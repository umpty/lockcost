IMAGE ?= mysql:8.4.13
CASE ?=

ifneq ($(shell docker version --format '{{.Server.Os}}' 2> /dev/null),linux)
COVERAGE := 35
endif

.PHONY: prove vet-prove

prove:
	LOCKCOST_PROVE="$(IMAGE)" LOCKCOST_CASE="$(CASE)" go test -tags prove -count 1 -v -timeout 40m -run TestProveAnswers ./cmd/lockcost

lint: vet-prove

vet-prove:
	go vet -tags prove ./cmd/lockcost

# The tests with servers take most of the twenty five minutes that this gives them.
test: export GOFLAGS += -timeout=25m
