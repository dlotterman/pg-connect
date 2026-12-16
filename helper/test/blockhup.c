/* TEST-ONLY launcher: blocks SIGHUP and execs its argument, as the pg_connect
 * worker does ("SIGHUP stays blocked across exec", docs/helper-contract.md
 * section 1). The integration test runs the helper through it so the reload
 * path is exercised with the inherited mask. */
#include <signal.h>
#include <unistd.h>
int main(int argc, char **argv) {
	sigset_t s;
	if (argc < 2) return 2;
	sigemptyset(&s);
	sigaddset(&s, SIGHUP);
	sigprocmask(SIG_BLOCK, &s, 0);
	execv(argv[1], argv + 1);
	return 127;
}
