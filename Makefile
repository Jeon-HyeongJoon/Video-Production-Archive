.PHONY: build build-windows test test-operational requirements requirements-lock ontology visual-deps archive-workspace-golden-update archive-workspace-golden-evidence verify

build:
	mkdir -p bin
	go build -o bin/archive-control ./cmd/archive-control
	go build -o bin/classificationcheck ./cmd/classificationcheck
	cp policies/classification-v4.yaml policies/classification.example.yaml bin/
	go build -o bin/archive-media ./cmd/archive-media
	go build -o bin/archive-archivist ./cmd/archive-archivist
	go build -o bin/archive-codex ./cmd/archive-codex
	go build -o bin/archivist-host ./cmd/archivist-host
	go build -o bin/archivist-fixture ./cmd/archivist-fixture
	go build -o bin/archive-secret ./cmd/archive-secret
	go build -o bin/archive-tray ./cmd/archive-tray

build-windows:
	mkdir -p bin/windows-amd64
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/archive-control.exe ./cmd/archive-control
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/classificationcheck.exe ./cmd/classificationcheck
	cp policies/classification-v4.yaml policies/classification.example.yaml bin/windows-amd64/
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/archive-media.exe ./cmd/archive-media
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/archive-codex.exe ./cmd/archive-codex
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/archivist-host.exe ./cmd/archivist-host
	GOOS=windows GOARCH=amd64 go build -o bin/windows-amd64/archive-secret.exe ./cmd/archive-secret
	GOOS=windows GOARCH=amd64 go build -ldflags '-H=windowsgui' -o bin/windows-amd64/archive-tray.exe ./cmd/archive-tray

test:
	go test ./...

test-operational:
	go run ./cmd/testevidence -operational

requirements:
	go run ./cmd/reqcheck

requirements-lock:
	go run ./cmd/reqcheck -update-lock

ontology:
	go run ./cmd/ontocheck

visual-deps:
	python3 -m pip install -r requirements-visual.txt
	python3 -m playwright install chromium

archive-workspace-golden-update:
	UPDATE_ARCHIVE_WORKSPACE_GOLDEN=1 go test -count=1 ./internal/adapter/httpcontrol -run '^(TestArchiveOrganizationWorkspaceMatchesOperatingSystemGolden|TestArchiveWorkspaceJobManagementWithArchivistPaneMatchesOperatingSystemGolden|TestWorkspaceRoutesJobListsAndCompletedResultsToPersistentJobDetail|TestNewArchiveWorkShowsExpectedRelativeOutputLayoutBeforeStart)$$'

archive-workspace-golden-evidence:
	./deploy/run-archive-workspace-golden-evidence.sh

verify: requirements ontology test
