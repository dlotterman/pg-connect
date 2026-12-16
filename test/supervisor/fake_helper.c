/*
 * Fake pg-connect-helper for supervisor tests. Obeys the launch contract
 * (docs/helper-contract.md section 1) and then plays a script.
 *
 * The --policy file doubles as the control file: "name=value" lines.
 *   script=ACTION;ACTION;...      default script ("S;R;loop")
 *   script.N=...                  used instead of "script" for the Nth start
 *   argv_out=PATH                 append argv and process facts per start
 *   hup_out=PATH                  append a line per SIGHUP received
 *   golden=PATH                   hex file for the "golden" action
 * The start counter lives in "<control>.count".
 *
 * Actions (separated by ';'):
 *   S | R                    send the 1-byte datagram
 *   P[:k=v,...]              send a stats packet; keys: wN=VALUE (N 0..27),
 *                            t=+-MS (time offset from now), len=N, hdr=8CHARS
 *   golden                   send the golden vector, time word patched to now
 *   empty                    send a 0-byte datagram
 *   raw:HEX                  send arbitrary bytes
 *   sleep:MS | exit:N | die:SIG | ignoreterm | hold
 *   flood:N                  send N valid packets without pausing
 *   loop                     one valid packet per second; SIGHUP is logged;
 *                            SIGTERM exits 0 (unless ignoreterm)
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>
#include <dirent.h>

#define NWORDS 28
static volatile sig_atomic_t got_term, got_hup;
static int ignore_term;
static uint64_t seq;
static char control_path[4096];
static char hup_out[4096];

static void on_term(int s) { (void) s; got_term = 1; }
static void on_hup(int s) { (void) s; got_hup = 1; }

static uint64_t now_ms(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (uint64_t) t.tv_sec * 1000 + t.tv_nsec / 1000000;
}

static void sleep_ms(long ms)
{
    struct timespec t = { ms / 1000, (ms % 1000) * 1000000L };
    nanosleep(&t, NULL);            /* interrupted by signals; callers re-check flags */
}

static void sendb(const void *buf, size_t n)
{
    /* Non-blocking; drop on EAGAIN per contract section 2. */
    (void) send(3, buf, n, MSG_DONTWAIT);
}

static void default_words(uint64_t w[NWORDS])
{
    int i;
    memset(w, 0, sizeof(uint64_t) * NWORDS);
    w[0] = ++seq; w[1] = now_ms(); w[2] = 1; w[3] = 1; w[4] = 2;
    for (i = 5; i <= 9; i++) w[i] = 10 + i - 5;     /* 10..14 */
    w[10] = 1; w[11] = 0x20010db800000001ULL; w[12] = 2; w[13] = 3;
    for (i = 14; i <= 26; i++) w[i] = i;
}

static void encode(unsigned char *out, const char *hdr, const uint64_t w[NWORDS])
{
    int i, j;
    memcpy(out, hdr, 8);
    for (i = 0; i < NWORDS; i++)
        for (j = 0; j < 8; j++)
            out[8 + i * 8 + j] = (unsigned char) (w[i] >> (8 * j));
}

/* P[:k=v,...] */
static void send_packet(const char *args)
{
    uint64_t w[NWORDS];
    unsigned char buf[4096];
    char hdr[9] = "PGCS0001";
    size_t len = 232;
    long toff = 0;
    char copy[512], *tok, *save = NULL;

    default_words(w);
    if (args)
    {
        snprintf(copy, sizeof(copy), "%s", args);
        for (tok = strtok_r(copy, ",", &save); tok; tok = strtok_r(NULL, ",", &save))
        {
            char *eq = strchr(tok, '=');
            if (!eq) continue;
            *eq++ = '\0';
            if (tok[0] == 'w') w[atoi(tok + 1) % NWORDS] = strtoull(eq, NULL, 0);
            else if (!strcmp(tok, "t")) toff = atol(eq);
            else if (!strcmp(tok, "len")) len = (size_t) atol(eq);
            else if (!strcmp(tok, "hdr")) snprintf(hdr, sizeof(hdr), "%.8s", eq);
        }
    }
    if (toff) w[1] = (uint64_t) ((int64_t) w[1] + toff);
    memset(buf, 0, sizeof(buf));
    encode(buf, hdr, w);
    sendb(buf, len > sizeof(buf) ? sizeof(buf) : len);
}

static int hexval(int c)
{
    return c >= '0' && c <= '9' ? c - '0' : c >= 'a' && c <= 'f' ? c - 'a' + 10 : c >= 'A' && c <= 'F' ? c - 'A' + 10 : -1;
}

static size_t unhex(const char *s, unsigned char *out, size_t max)
{
    size_t n = 0;
    while (s[0] && s[1] && n < max)
    {
        int a = hexval(s[0]), b = hexval(s[1]);
        if (a < 0 || b < 0) break;
        out[n++] = (unsigned char) (a * 16 + b);
        s += 2;
    }
    return n;
}

static void send_golden(const char *path)
{
    FILE *f = fopen(path, "r");
    char line[1024];
    unsigned char buf[600];
    size_t n;
    uint64_t t = now_ms();
    int j;
    if (!f) _exit(2);
    if (!fgets(line, sizeof(line), f)) _exit(2);
    fclose(f);
    n = unhex(line, buf, sizeof(buf));
    if (n != 232) _exit(2);
    for (j = 0; j < 8; j++) buf[8 + 8 + j] = (unsigned char) (t >> (8 * j));  /* word 1 */
    sendb(buf, n);
}

static void log_hups(void)
{
    if (got_hup)
    {
        FILE *f;
        got_hup = 0;
        f = hup_out[0] ? fopen(hup_out, "a") : NULL;
        if (f) { fputs("hup\n", f); fclose(f); }
    }
}

static void loop(void)
{
    uint64_t next = now_ms();
    for (;;)
    {
        log_hups();
        if (got_term && !ignore_term)
        {
            if (hup_out[0]) { char p[4200]; FILE *f; snprintf(p, sizeof(p), "%s.term", hup_out); f = fopen(p, "a"); if (f) { fputs("term\n", f); fclose(f); } }
            _exit(0);
        }
        got_term = 0;
        if (now_ms() >= next) { send_packet(NULL); next += 1000; }
        sleep_ms(20);
    }
}

static void run_action(char *a)
{
    char *arg = strchr(a, ':');
    if (arg) *arg++ = '\0';
    if (!strcmp(a, "S")) sendb("S", 1);
    else if (!strcmp(a, "R")) sendb("R", 1);
    else if (!strcmp(a, "P")) send_packet(arg);
    else if (!strcmp(a, "empty")) sendb("", 0);
    else if (!strcmp(a, "raw") && arg) { unsigned char b[1024]; size_t n = unhex(arg, b, sizeof(b)); sendb(b, n); }
    else if (!strcmp(a, "sleep") && arg) { long ms = atol(arg); uint64_t end = now_ms() + ms; while (now_ms() < end) { log_hups(); sleep_ms(10); } }
    else if (!strcmp(a, "exit") && arg) _exit(atoi(arg));
    else if (!strcmp(a, "die") && arg) { signal(atoi(arg), SIG_DFL); kill(getpid(), atoi(arg)); for (;;) pause(); }
    else if (!strcmp(a, "ignoreterm")) ignore_term = 1;
    else if (!strcmp(a, "hold")) { for (;;) { log_hups(); if (got_term && !ignore_term) _exit(0); got_term = 0; sleep_ms(20); } }
    else if (!strcmp(a, "flood") && arg) { long n = atol(arg); while (n-- > 0) send_packet(NULL); }
    else if (!strcmp(a, "loop")) loop();
    else _exit(2);
}

static void read_control(const char *path, int nth, char *script, size_t scriptsz, char *argv_out, size_t outsz, char *golden, size_t gsz)
{
    FILE *f = fopen(path, "r");
    char line[2048], key[32];
    int have_specific = 0;
    snprintf(key, sizeof(key), "script.%d", nth);
    snprintf(script, scriptsz, "S;R;loop");
    argv_out[0] = hup_out[0] = golden[0] = '\0';
    if (!f) return;
    while (fgets(line, sizeof(line), f))
    {
        char *eq = strchr(line, '='), *nl;
        if (!eq) continue;
        *eq++ = '\0';
        if ((nl = strchr(eq, '\n'))) *nl = '\0';
        if (!strcmp(line, key)) { snprintf(script, scriptsz, "%s", eq); have_specific = 1; }
        else if (!strcmp(line, "script") && !have_specific) snprintf(script, scriptsz, "%s", eq);
        else if (!strcmp(line, "argv_out")) snprintf(argv_out, outsz, "%s", eq);
        else if (!strcmp(line, "hup_out")) snprintf(hup_out, sizeof(hup_out), "%s", eq);
        else if (!strcmp(line, "golden")) snprintf(golden, gsz, "%s", eq);
    }
    fclose(f);
}

static int next_count(const char *path)
{
    char p[4200];
    int n = 0;
    FILE *f;
    snprintf(p, sizeof(p), "%s.count", path);
    f = fopen(p, "r");
    if (f) { if (fscanf(f, "%d", &n) != 1) n = 0; fclose(f); }
    n++;
    f = fopen(p, "w");
    if (f) { fprintf(f, "%d\n", n); fclose(f); }
    return n;
}

/* Facts the launch-hygiene tests check: fds, stdin, signal state, parent death. */
static void write_facts(const char *path, int argc, char **argv)
{
    FILE *f;
    DIR *d;
    struct dirent *e;
    char buf[4096], line[256];
    int sig = -1, i, fl, fds[64], nfds = 0;
    ssize_t n;
    FILE *st;
    /* List descriptors before opening our own output file. */
    d = opendir("/proc/self/fd");
    while (d && (e = readdir(d)))
        if (e->d_name[0] != '.') { int fd = atoi(e->d_name); if (fd != dirfd(d) && nfds < 64) fds[nfds++] = fd; }
    if (d) closedir(d);
    f = fopen(path, "a");
    if (!f) return;
    fprintf(f, "START pid=%d ppid=%d\n", (int) getpid(), (int) getppid());
    for (i = 0; i < argc; i++) fprintf(f, "ARG %s\n", argv[i]);
    for (i = 0; i < nfds; i++) fprintf(f, "FD %d\n", fds[i]);
    n = readlink("/proc/self/fd/0", buf, sizeof(buf) - 1);
    if (n > 0) { buf[n] = 0; fprintf(f, "STDIN %s\n", buf); }
    fl = fcntl(3, F_GETFD);
    fprintf(f, "FD3_CLOEXEC %d\n", fl >= 0 ? !!(fl & FD_CLOEXEC) : -1);
    prctl(PR_GET_PDEATHSIG, &sig);
    fprintf(f, "PDEATHSIG %d\n", sig);
    st = fopen("/proc/self/status", "r");
    while (st && fgets(line, sizeof(line), st))
        if (!strncmp(line, "SigBlk", 6) || !strncmp(line, "SigIgn", 6) || !strncmp(line, "SigCgt", 6)) fputs(line, f);
    if (st) fclose(st);
    fprintf(f, "END\n");
    fclose(f);
}

static int takes_value(const char *flag)
{
    static const char *flags[] = { "--authority", "--endpoint", "--vpc", "--ca-file", "--key-file", "--grant-file",
        "--policy", "--backend", "--listen-port", "--http", "--max-connections", "--max-pending",
        "--max-connections-per-peer", "--setup-timeout-ms", "--drain-timeout-ms", "--keepalive-ms", "--oauth-issuer", "--oauth-audience", "--oauth-identity-claim", "--oauth-ca-file", "--oauth-socket", "--status-fd", NULL };
    int i;
    for (i = 0; flags[i]; i++) if (!strcmp(flags[i], flag)) return 1;
    return 0;
}

int main(int argc, char **argv)
{
    int i, type = 0, fl;
    socklen_t tl = sizeof(type);
    const char *policy = NULL, *key = NULL, *grant = NULL, *authority = NULL, *vpc = NULL, *http = NULL, *sfd = NULL;
    char script[4096], argv_out[4096], golden[4096], *a, *save = NULL;
    struct sigaction sa;
    sigset_t none;

    /* Launch contract: wrong first argument is exit 2 without touching fd 3. */
    if (argc < 2 || strcmp(argv[1], "pgc-supervised-v1") != 0) return 2;
    for (i = 2; i < argc; i += 2)
    {
        if (!takes_value(argv[i]) || i + 1 >= argc) return 2;
        if (!strcmp(argv[i], "--policy")) policy = argv[i + 1];
        else if (!strcmp(argv[i], "--key-file")) key = argv[i + 1];
        else if (!strcmp(argv[i], "--grant-file")) grant = argv[i + 1];
        else if (!strcmp(argv[i], "--authority")) authority = argv[i + 1];
        else if (!strcmp(argv[i], "--vpc")) vpc = argv[i + 1];
        else if (!strcmp(argv[i], "--http")) http = argv[i + 1];
        else if (!strcmp(argv[i], "--status-fd")) sfd = argv[i + 1];
        else if (argv[i + 1][0] == '\0') return 2;
        else if (!strcmp(argv[i], "--listen-port") || !strcmp(argv[i], "--max-connections") || !strcmp(argv[i], "--max-pending") ||
                 !strcmp(argv[i], "--max-connections-per-peer") || !strcmp(argv[i], "--setup-timeout-ms") ||
                 !strcmp(argv[i], "--drain-timeout-ms") || !strcmp(argv[i], "--keepalive-ms"))
            if (atol(argv[i + 1]) <= 0) return 2;
    }
    if (!authority || !vpc || !policy || (!key == !grant) || !sfd || strcmp(sfd, "3") != 0) return 2;
    if (http && strcmp(http, "auto") && strcmp(http, "h3") && strcmp(http, "h2")) return 2;
    if (getsockopt(3, SOL_SOCKET, SO_TYPE, &type, &tl) != 0 || type != SOCK_DGRAM) return 2;
    fl = fcntl(3, F_GETFD);
    fcntl(3, F_SETFD, fl | FD_CLOEXEC);

    snprintf(control_path, sizeof(control_path), "%s", policy);
    i = next_count(control_path);
    read_control(control_path, i, script, sizeof(script), argv_out, sizeof(argv_out), golden, sizeof(golden));
    if (argv_out[0]) write_facts(argv_out, argc, argv);

    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = on_term; sigaction(SIGTERM, &sa, NULL);
    sa.sa_handler = on_hup; sigaction(SIGHUP, &sa, NULL);
    sigemptyset(&none);
    sigprocmask(SIG_SETMASK, &none, NULL);      /* SIGHUP was left blocked across exec */

    for (a = strtok_r(script, ";", &save); a; a = strtok_r(NULL, ";", &save))
    {
        if (!strcmp(a, "golden")) { send_golden(golden); continue; }
        run_action(a);
    }
    return 0;
}
