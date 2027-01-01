.PHONY: test-release test-release-local

test-release: test-release-local
	python3 scripts/test_release.py evidence

test-release-local:
	python3 scripts/test_release.py local
