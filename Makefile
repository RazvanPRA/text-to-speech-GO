# Thin wrapper over ./dev.sh (make is not required on Windows: use ./dev.sh directly).
TARGETS := up down logs ps psql tools fmt lint test check e2e health help
.PHONY: $(TARGETS)
$(TARGETS):
	@./dev.sh $@
