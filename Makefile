# pg_connect: PostgreSQL extension (PGXS) plus its Go helper (helper/).
#   make && sudo make install          builds and installs both (Go 1.27+ on PATH)
#   make HELPER_BUILD=no               extension only (no Go needed)
#   make install HELPER=/path/to/pg-connect-helper   install a prebuilt helper instead
# HELPER_BUILD=auto (the default) builds the helper when $(GO) is found and says so when it is not.
.DEFAULT_GOAL := all
EXTENSION = pg_connect
MODULE_big = pg_connect
OBJS = src/pg_connect.o src/pg_connect_sql.o
DATA = sql/pg_connect--0.1.0.sql sql/pg_connect--0.1.0--0.1.1.sql \
       sql/pg_connect--0.1.1.sql sql/pg_connect--0.1.1--0.1.2.sql sql/pg_connect--0.1.2.sql \
       sql/pg_connect--0.1.2--0.2.0.sql sql/pg_connect--0.2.0.sql \
       sql/pg_connect--0.2.0--0.3.0.sql sql/pg_connect--0.3.0.sql
REGRESS = package
REGRESS_OPTS += --inputdir=$(srcdir)/test/pgxs
# The OAuth validator module (src/pg_connect_oauth.c) needs PostgreSQL >= 18 headers
# (libpq/oauth.h, which also pulls in gssapi.h: install libkrb5-dev / krb5-devel). It is
# built when pg_config --version is >= 18 and skipped on 15-17. PG_OAUTH=no skips it on
# any version; PG_OAUTH=yes insists on it.
PG_CONFIG ?= pg_config
PG_OAUTH ?= auto
PG_MAJOR_NUM := $(shell $(PG_CONFIG) --version 2>/dev/null | sed -E 's/^[^0-9]*([0-9]+).*/\1/')
ifneq ($(filter-out no,$(PG_OAUTH)),)
ifeq ($(shell [ "0$(PG_MAJOR_NUM)" -ge 18 ] 2>/dev/null && echo yes),yes)
MODULES = src/pg_connect_oauth
else ifeq ($(PG_OAUTH),yes)
$(error PG_OAUTH=yes but PostgreSQL $(PG_MAJOR_NUM) has no OAuth validator API (needs 18 or newer))
endif
endif
# Catch PostgreSQL API changes at compile time on every supported major.
PG_CPPFLAGS += -Werror=implicit-function-declaration -Werror=incompatible-pointer-types
GO ?= go
HELPER_BUILD ?= auto
HELPER_OUT = helper/bin/pg-connect-helper
ifeq ($(HELPER_BUILD),auto)
HELPER_BUILD := $(if $(shell command -v $(GO) 2>/dev/null),yes,no)
ifeq ($(HELPER_BUILD),no)
# Often sudo with a reduced PATH at install time: install the helper an earlier
# unprivileged make built, if there is one.
HELPER ?= $(wildcard $(HELPER_OUT))
$(info pg_connect: '$(GO)' not found; $(if $(HELPER),installing the helper built earlier ($(HELPER)),building the extension only (set GO=, or HELPER= at install)))
endif
endif
ifeq ($(HELPER_BUILD),yes)
HELPER ?= $(HELPER_OUT)
else
HELPER ?=
endif
PGXS := $(shell $(PG_CONFIG) --pgxs 2>/dev/null)
ifeq ($(strip $(PGXS)),)
$(error Could not get PGXS from PG_CONFIG='$(PG_CONFIG)'; install PostgreSQL server development files or set PG_CONFIG to the matching pg_config)
endif
ifeq ($(wildcard $(PGXS)),)
$(error PGXS makefile '$(PGXS)' from PG_CONFIG='$(PG_CONFIG)' does not exist; install PostgreSQL server development files)
endif
include $(PGXS)

src/pg_connect.o src/pg_connect.bc: $(srcdir)/src/parent_death.h $(srcdir)/src/pg_connect_oauth.h $(srcdir)/src/pg_connect.h
src/pg_connect_sql.o src/pg_connect_sql.bc: $(srcdir)/src/pg_connect.h
src/pg_connect_oauth.o: $(srcdir)/src/pg_connect_oauth.h

.PHONY: install-helper uninstall-helper helper
ifeq ($(HELPER_BUILD),yes)
all: helper
# Go caches the build, so always asking it is cheap and never stale.
# CGO off: a static binary, independent of the server's libc.
helper:
	cd $(srcdir)/helper && CGO_ENABLED=0 $(GO) build -trimpath -o bin/pg-connect-helper ./cmd/pg-connect-helper
clean: clean-helper
.PHONY: clean-helper
clean-helper:
	rm -f $(srcdir)/$(HELPER_OUT)
endif
ifneq ($(strip $(HELPER)),)
install: install-helper
install-helper:
	@test -f '$(HELPER)' || { echo 'HELPER=$(HELPER) is not a file' >&2; exit 1; }
	$(MKDIR_P) '$(DESTDIR)$(bindir)'
	$(INSTALL_PROGRAM) '$(HELPER)' '$(DESTDIR)$(bindir)/pg-connect-helper'
endif
uninstall: uninstall-helper
uninstall-helper:
	rm -f '$(DESTDIR)$(bindir)/pg-connect-helper'
