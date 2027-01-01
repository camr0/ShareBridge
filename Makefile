.PHONY: test-release test-release-local

test-release:
	python3 scripts/test_release.py full

test-release-local:
	python3 scripts/test_release.py local
