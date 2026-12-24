JUNIT_XML ?= junit.xml
chromium_applications_dir := /Applications

.PHONY: test
# At two jobs, the first finished worker claims the TS lane with atomic mkdir.
# Rust and Go root share a lane so the helper is copied under the Cargo lock.
# On interruption, include descendants (evernet-cache starts a separate session).
# Keep live PIDs as roots across scans when exiting workers orphan their children.
test:
	@set -eu; \
	if [ -d "$(JUNIT_XML)" ]; then \
		printf '%s\n' "JUnit output path is a directory: $(JUNIT_XML)" >&2; exit 1; \
	fi; \
	jobs=$${EVERNET_TEST_JOBS-}; \
	if [ "$${EVERNET_TEST_JOBS+x}" != x ]; then \
		cpus=$$(nproc 2>/dev/null || printf 1); \
		if [ "$$cpus" -ge 8 ]; then jobs=3; else jobs=2; fi; \
	fi; \
	case "$$jobs" in \
		''|*[!0-9]*|0*) printf '%s\n' 'EVERNET_TEST_JOBS must be a positive integer (e.g. 1, 2 or 3)' >&2; exit 2 ;; \
	esac; \
	tmp=$$(mktemp -d "$${TMPDIR:-/tmp}/evernet-test.XXXXXXXX"); \
	trap 'rm -rf "$$tmp"' 0; \
	stop_tests() { \
		trap '' HUP INT TERM; \
		children=; \
		for round in 1 2 3 4 5 kill; do \
			ps -eo pid=,ppid=,stat= > "$$tmp/processes" & \
			scanner=$$!; wait "$$scanner" || break; \
			children=$$(awk -v root=$$$$ -v scanner="$$scanner" -v known="$$children" ' \
				BEGIN { \
					tracked[root] = 1; \
					n = split(known, ids); \
					for (i = 1; i <= n; i++) tracked[ids[i]] = 1; \
				} \
				$$1 != scanner && $$3 !~ /^Z/ { parent[$$1] = $$2 } \
				END { for (pid in parent) { \
					for (p = pid; p in parent && !(p in tracked) && p != parent[p]; p = parent[p]) {} \
					if (p in tracked && pid != root) printf "%s ", pid; \
				} }' "$$tmp/processes"); \
			[ -n "$$children" ] || break; \
			if [ "$$round" = kill ]; then \
				kill -KILL $$children 2>/dev/null || :; \
			else \
				kill -TERM $$children 2>/dev/null || :; \
				sleep 0.1; \
			fi; \
		done; \
		wait; \
		exit 1; \
	}; \
	trap stop_tests HUP INT TERM; \
	export NODE_COMPILE_CACHE="$$tmp/node-compile-cache"; \
	runner_paths() { \
		case "$$1" in \
			go/*) kind=go; log="$$tmp/$${1#go/}.json"; path=$$log ;; \
			rust) kind=rust; log="$$tmp/cargo.log"; path=$$log ;; \
			*) kind=junit; name=$$(printf '%s' "$$1" | tr / -); \
				path="$$tmp/$$name"; log="$$path.log" ;; \
		esac; \
	}; \
	protocol_lane() { \
		runner_paths go/protocol; \
		code=0; \
		(cd protocol && GOWORK=off go test -count=1 -json ./...) > "$$log" 2>&1 || code=$$?; \
		printf '%s\n' "$$code" > "$$log.status"; \
	}; \
	rust_go_lane() { \
		if [ -f core/rust/Cargo.toml ]; then \
			if [ -f core/rust/Cargo.lock ]; then \
				rust=core/rust; locked=--locked; \
			else \
				rust="$$tmp/core/rust"; locked=; \
				mkdir -p "$$tmp/core"; cp -R core/rust "$$rust"; \
			fi; \
			runner_paths rust; \
			code=0; \
			cache=; \
			if [ -z "$${CARGO_TARGET_DIR:-}" ] && command -v evernet-cache >/dev/null 2>&1; then \
				cache=evernet-cache; \
			fi; \
			$$cache sh -ec '\
				rust=$$1; tmp=$$2; shift 2; \
				export CARGO_TARGET_DIR="$${CARGO_TARGET_DIR:-$$tmp/target}" CARGO_TERM_COLOR=never; \
				case "$$CARGO_TARGET_DIR" in /*) ;; *) CARGO_TARGET_DIR="$$PWD/$$CARGO_TARGET_DIR" ;; esac; \
				cd "$$rust"; \
				cargo test --workspace --no-fail-fast "$$@"; \
				helper="$$CARGO_TARGET_DIR/debug/evernet-matrix-helper"; \
				if [ -z "$${EVERNET_TEST_HELPER_BIN:-}" ] && [ -x "$$helper" ]; then \
					cp "$$helper" "$$tmp/evernet-matrix-helper"; \
				fi' sh "$$rust" "$$tmp" $$locked > "$$log" 2>&1 || code=$$?; \
			printf '%s\n' "$$code" > "$$log.status"; \
			if [ "$$code" -eq 0 ] && [ -x "$$tmp/evernet-matrix-helper" ]; then \
				export EVERNET_TEST_HELPER_BIN="$$tmp/evernet-matrix-helper"; \
			fi; \
		fi; \
		runner_paths go/root; \
		code=0; \
		GOWORK=off go test -count=1 -json ./... > "$$log" 2>&1 || code=$$?; \
		printf '%s\n' "$$code" > "$$log.status"; \
	}; \
	find_chromium() { \
		set -- "$${CHROMIUM_PATH:-}"; \
		browsers_path=$${PLAYWRIGHT_BROWSERS_PATH:-}; \
		if [ "$$browsers_path" = 0 ]; then browsers_path=./node_modules/playwright-core/.local-browsers; fi; \
		xdg_browsers_path=; \
		if [ -n "$${XDG_CACHE_HOME:-}" ] && [ "$$(uname -s)" = Linux ]; then \
			xdg_browsers_path="$$XDG_CACHE_HOME/ms-playwright"; \
		fi; \
		for cache in "$$browsers_path" "$$xdg_browsers_path" "$${HOME:+$$HOME/Library/Caches/ms-playwright}" "$${HOME:+$$HOME/.cache/ms-playwright}"; do \
			[ -n "$$cache" ] || continue; \
			set -- "$$@" \
				"$$cache"/chromium*/chrome-linux*/chrome \
				"$$cache"/chromium*/chrome-mac*/Chromium.app/Contents/MacOS/Chromium \
				"$$cache"/chromium*/chrome-mac*/"Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing" \
				"$$cache"/chromium*/chrome-win*/chrome.exe \
				"$$cache"/chromium*/chrome-*/headless_shell \
				"$$cache"/chromium*/chrome-headless-shell*/chrome-headless-shell \
				"$$cache"/chromium*/chrome-headless-shell*/chrome-headless-shell.exe \
				"$$cache"/chrome-headless-shell*/chrome-headless-shell \
				"$$cache"/chrome-headless-shell*/chrome-headless-shell*/chrome-headless-shell; \
		done; \
		set -- "$$@" \
			"$(chromium_applications_dir)/Google Chrome.app/Contents/MacOS/Google Chrome" \
			"$(chromium_applications_dir)/Chromium.app/Contents/MacOS/Chromium"; \
		for browser in google-chrome chromium chromium-browser; do \
			if candidate=$$(command -v "$$browser"); then set -- "$$@" "$$candidate"; fi; \
		done; \
		node --experimental-strip-types --input-type=module -e "$$(printf '%s\n' \
			'import { executableChromiumPaths, launchFirstChromium } from "./src/chromium-launch.mts";' \
			'const { browser, executablePath } = await launchFirstChromium(executableChromiumPaths(process.argv.slice(1)));' \
			'await browser.close();' \
			'console.log(executablePath);')" -- "$$@" 2>/dev/null; \
	}; \
	ts_lane() { \
		for package in packages/shared-ts apps/desktop/web; do \
			[ -f "$$package/package.json" ] || continue; \
			runner_paths "$$package"; \
			code=0; \
			(cd "$$package" || exit; \
				export JUNIT_OUTPUT_FILE="$$path.xml"; \
				[ -f package-lock.json ] || { printf '%s\n' "Missing package-lock.json in $$package" >&2; exit 1; }; \
				if command -v sha256sum > /dev/null 2>&1; then \
					lock_hash=$$(sha256sum < package-lock.json) || exit $$?; \
				else \
					lock_hash=$$(shasum -a 256 < package-lock.json) || exit $$?; \
				fi; \
				lock_hash=$${lock_hash%% *}; \
				marker=node_modules/.evernet-lock.sha256; \
				if [ ! -x ./node_modules/.bin/vitest ] || [ ! -f "$$marker" ] || [ "$$(cat "$$marker")" != "$$lock_hash" ]; then \
					PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 npm ci --prefer-offline --no-audit --no-fund || exit $$?; \
					[ -x ./node_modules/.bin/vitest ] || { printf '%s\n' "Missing or nonexecutable local Vitest in $$package" >&2; exit 1; }; \
					printf '%s\n' "$$lock_hash" > "$$marker" || exit $$?; \
				fi; \
				if [ -x ./node_modules/.bin/playwright-core ]; then \
					if browser=$$(find_chromium); then \
						export CHROMIUM_PATH="$$browser"; \
					else \
						unset CHROMIUM_PATH; \
						./node_modules/.bin/playwright-core install chromium || exit $$?; \
					fi; \
				fi; \
				npm run build && npm run test:junit) > "$$log" 2>&1 || code=$$?; \
			printf '%s\n' "$$code" > "$$log.status"; \
		done; \
	}; \
	worker() { \
		"$$1"; \
		if [ "$$jobs" = 2 ] && mkdir "$$tmp/ts-claimed" 2>/dev/null; then ts_lane; fi; \
	}; \
	status=0; \
	case "$$jobs" in \
		1) (protocol_lane; (rust_go_lane); ts_lane) & pids=$$! ;; \
		*) worker rust_go_lane & pids=$$!; \
			worker protocol_lane & pids="$$pids $$!"; \
			if [ "$$jobs" != 2 ]; then ts_lane & pids="$$pids $$!"; fi ;; \
	esac; \
	for pid in $$pids; do wait "$$pid" || status=1; done; \
	set --; \
	for runner in go/protocol go/root rust packages/shared-ts apps/desktop/web; do \
		case "$$runner" in \
			go/*) ;; \
			rust) [ -f core/rust/Cargo.toml ] || continue ;; \
			*) [ -f "$$runner/package.json" ] || continue ;; \
		esac; \
		runner_paths "$$runner"; \
		code=$$(cat "$$log.status") || code=1; \
		if [ "$$code" -ne 0 ]; then cat "$$log" >&2 || :; status=1; fi; \
		set -- "$$@" -runner "$$kind=$$code=$$runner=$$path"; \
	done; \
	GOWORK=off go run ./tools/junitmerge -check -out "$(JUNIT_XML)" "$$@" & \
	wait $$! || status=1; \
	exit "$$status"

.PHONY: verify-s1 verify-s1-desktop
verify-s1:
	@python3 tools/verify-s1/run.py

verify-s1-desktop:
	@python3 -B tools/verify-s1/desktop.py

# Quote the scenario regex as part of a single shell argument.
s4_run := ^TestS4Live$$
ifneq ($(strip $(value VERIFY_S4_RUN)),)
s4_run := $(s4_run)/^($(subst ','"'"',$(value VERIFY_S4_RUN)))$$
endif

.PHONY: verify-s4
verify-s4:
	@test -n "$(VERIFY_S4_SERVER)" || { printf '%s\n' 'VERIFY_S4_SERVER is required' >&2; exit 2; }
	@test -n "$(VERIFY_S4_IMAGE)" || { printf '%s\n' 'VERIFY_S4_IMAGE is required' >&2; exit 2; }
	@test -n "$(VERIFY_S4_ENTRY)" || { printf '%s\n' 'VERIFY_S4_ENTRY is required' >&2; exit 2; }
	@test -n "$(VERIFY_S4_HELPER)" || { printf '%s\n' 'VERIFY_S4_HELPER is required' >&2; exit 2; }
	@test -n "$(VERIFY_S4_EASYTIER)" || { printf '%s\n' 'VERIFY_S4_EASYTIER is required' >&2; exit 2; }
	@GOWORK=off go test -mod=readonly -count=1 -timeout=20m ./tools/verify-s4 -run '$(s4_run)' -args \
		-verify-s4 \
		-verify-s4-server "$(VERIFY_S4_SERVER)" \
		-verify-s4-image "$(VERIFY_S4_IMAGE)" \
		-verify-s4-entry "$(VERIFY_S4_ENTRY)" \
		-verify-s4-helper "$(VERIFY_S4_HELPER)" \
		-verify-s4-easytier "$(VERIFY_S4_EASYTIER)"
