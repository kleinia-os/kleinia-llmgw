// SPDX-License-Identifier: Apache-2.0
/*
 * test_fwd — offline unit tests for the fwd HTTP layer and the sys.llm
 * skill handlers, plus a --probe mode used by test_e2e.sh against a live
 * llmgwd.
 *
 *   ./test_fwd                              offline suite (stub server)
 *   ./test_fwd --probe HOST:PORT TOKEN [MODEL]   e2e probe vs llmgwd
 *
 * sysagent_llm.c is #included with SYSAGENT_LLM_NO_MAIN so the skill
 * handlers (gw_call, shape_reply, token loading) are tested directly,
 * without any ACB kernel / libagent dependency.  The offline stub is a
 * forked child of this binary serving canned responses on a port in the
 * 18480-18499 range.
 */
#define SYSAGENT_LLM_NO_MAIN
#include "sysagent_llm.c"

#include <arpa/inet.h>
#include <errno.h>
#include <netinet/in.h>
#include <signal.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static int failures, checks;
static pid_t stub_pid;
static volatile int *stub_count;	/* requests served so far */
static volatile int *stub_usage_rows;	/* rows in the next /internal/usage reply */

static void check(int cond, const char *fmt, ...)
	__attribute__((format(printf, 2, 3)));
static void check(int cond, const char *fmt, ...)
{
	va_list ap;

	checks++;
	printf("%s - ", cond ? "ok" : "FAIL");
	va_start(ap, fmt);
	vprintf(fmt, ap);
	va_end(ap);
	printf("\n");
	if (!cond)
		failures++;
}

static int has(const char *hay, const char *needle)
{
	return strstr(hay, needle) != NULL;
}

/* number of non-overlapping occurrences of needle in hay */
static int count_occ(const char *hay, const char *needle)
{
	int n = 0;
	size_t l = strlen(needle);
	const char *p;

	for (p = strstr(hay, needle); p; p = strstr(p + l, needle))
		n++;
	return n;
}

/* string-aware bracket balance: 1 when s is one closed JSON document
 * whose brackets all match and never sit inside an unterminated string */
static int balanced(const char *s)
{
	int depth = 0, instr = 0;
	char stack[64];

	for (; *s; s++) {
		if (instr) {
			if (*s == '\\')
				s++;	/* the escaped byte cannot close it */
			else if (*s == '"')
				instr = 0;
			continue;
		}
		switch (*s) {
		case '"':
			instr = 1;
			break;
		case '{':
		case '[':
			if (depth == 64)
				return 0;
			stack[depth++] = *s;
			break;
		case '}':
		case ']':
			if (!depth ||
			    stack[--depth] != (*s == '}' ? '{' : '['))
				return 0;
			break;
		}
	}
	return depth == 0 && !instr;
}

/* ------------------------------------------------------------------ */
/* stub server (child process)                                         */

static int stub_write_all(int fd, const void *buf, size_t len)
{
	const char *p = buf;

	while (len) {
		ssize_t n = write(fd, p, len);

		if (n < 0) {
			if (errno == EINTR)
				continue;
			return -1;
		}
		p += n;
		len -= (size_t)n;
	}
	return 0;
}

static void respond_hdr(int fd, int status, const char *reason,
			const char *ct, const char *extra_name,
			const char *extra_val, const char *body)
{
	char head[512];

	if (extra_name && extra_val)
		snprintf(head, sizeof(head),
			 "HTTP/1.1 %d %s\r\nContent-Type: %s\r\n"
			 "%s: %s\r\nContent-Length: %zu\r\n"
			 "Connection: close\r\n\r\n",
			 status, reason, ct, extra_name, extra_val,
			 strlen(body));
	else
		snprintf(head, sizeof(head),
			 "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %zu\r\n"
			 "Connection: close\r\n\r\n",
			 status, reason, ct, strlen(body));
	stub_write_all(fd, head, strlen(head));
	stub_write_all(fd, body, strlen(body));
}

static void respond(int fd, int status, const char *reason, const char *ct,
		    const char *body)
{
	respond_hdr(fd, status, reason, ct, NULL, NULL, body);
}

/* 200 response framing the given raw chunked body (size lines included) */
static void respond_chunked_raw(int fd, const char *raw)
{
	static const char head[] =
		"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n"
		"Connection: close\r\n\r\n";

	stub_write_all(fd, head, sizeof(head) - 1);
	stub_write_all(fd, raw, strlen(raw));
}

/* ---- /internal/usage replies, shaped like llmgwd's ----
 * llmgwd answers a map[string]any, which Go encodes with sorted keys, so
 * "recent" is followed by "since" and must be located by name. The rows
 * mirror store.UsageRow (about 340 bytes each). rows ==
 * USAGE_ROWS_HUGE_AGGS swaps the aggregate maps for ones that alone exceed
 * the agentfs cap. */
#define USAGE_ROWS_HUGE_AGGS	(-1)

#define USAGE_PREFIX \
	"{\"by_aid\":{\"7\":{\"requests\":9}}," \
	"\"by_key\":{\"opencode\":{\"requests\":9,\"in\":900,\"out\":450}}," \
	"\"by_model\":{\"model-a\":{\"requests\":9}}," \
	"\"by_source\":{\"primary\":{\"requests\":9}},\"recent\":["
#define USAGE_SUFFIX "],\"since\":\"2026-11-29T00:00:00Z\"}"

/* one call-log row, without its separator comma */
static size_t usage_row(int i, char *buf, size_t cap)
{
	return (size_t)snprintf(buf, cap,
		"{\"TS\":\"2026-11-20T10:00:00Z\",\"ReqID\":\"req_%04x\","
		"\"KeyID\":1,\"KeyName\":\"opencode\",\"AID\":\"\","
		"\"SourceID\":1,\"SourceName\":\"primary\","
		"\"ClientFormat\":\"chat\",\"ModelAlias\":\"model-a\","
		"\"UpstreamModel\":\"vendor/model-x\",\"In\":%d,\"Out\":%d,"
		"\"CacheRead\":0,\"CacheWrite\":0,\"Reasoning\":%d,"
		"\"Cost\":0.0012,\"LatencyMS\":%d,\"TTFTMS\":80,\"Stream\":true,"
		"\"Status\":200,\"Degraded\":false,\"Estimated\":false}",
		i, 100 + i, 50 + i, i % 7, 120 + i);
}

static const char *usage_reply(int rows)
{
	static char buf[64 * 1024];
	size_t n = 0;
	int i, nrows = rows == USAGE_ROWS_HUGE_AGGS ? 3 : rows;

	if (rows == USAGE_ROWS_HUGE_AGGS) {
		n += (size_t)snprintf(buf + n, sizeof(buf) - n,
				      "{\"by_key\":{");
		for (i = 0; i < 120; i++)
			n += (size_t)snprintf(buf + n, sizeof(buf) - n,
				"%s\"app-%03d\":{\"requests\":%d,\"in\":1000,\"out\":500}",
				i ? "," : "", i, i);
		n += (size_t)snprintf(buf + n, sizeof(buf) - n,
				      "},\"recent\":[");
	} else {
		n += (size_t)snprintf(buf + n, sizeof(buf) - n, "%s",
				      USAGE_PREFIX);
	}
	for (i = 0; i < nrows; i++) {
		if (i)
			buf[n++] = ',';
		n += usage_row(i, buf + n, sizeof(buf) - n);
	}
	n += (size_t)snprintf(buf + n, sizeof(buf) - n, "%s", USAGE_SUFFIX);
	buf[n] = '\0';
	return buf;
}

/* the id llmgw stamps on metered chat replies (req_ + 16 hex) */
#define STUB_REQ_ID "req_deadbeef1234abcd"

/* case-insensitive header lookup inside [buf, buf+hdr_end) */
static int stub_header(const char *buf, size_t hdr_end, const char *name,
		       char *out, size_t outsz)
{
	size_t nlen = strlen(name);
	size_t i = 0;

	while (i < hdr_end) {
		size_t lend = i;
		size_t colon;

		while (lend < hdr_end && buf[lend] != '\n')
			lend++;
		colon = i;
		while (colon < lend && buf[colon] != ':')
			colon++;
		if (colon < lend && colon - i == nlen &&
		    !strncasecmp(buf + i, name, nlen)) {
			size_t s = colon + 1, e = lend;

			while (s < e && (buf[s] == ' ' || buf[s] == '\t'))
				s++;
			if (e > s && buf[e - 1] == '\r')
				e--;
			if (e - s >= outsz)
				e = s + outsz - 1;
			memcpy(out, buf + s, e - s);
			out[e - s] = '\0';
			return 1;
		}
		i = lend + 1;
	}
	return 0;
}

static void stub_serve_conn(int fd)
{
	char req[8192], method[16], path[128];
	char v[256], v2[256], body[4096];
	size_t len = 0, hdr_end = 0;
	struct timeval tv = { .tv_sec = 5, .tv_usec = 0 };
	int got_head = 0, i;

	setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
	while (len < sizeof(req) - 1) {
		ssize_t n;
		size_t cl, need;

		if (got_head) {
			if (stub_header(req, hdr_end, "Content-Length", v,
					sizeof(v))) {
				cl = (size_t)strtoul(v, NULL, 10);
				need = hdr_end + 4 + cl;
				if (len >= need)
					break;
			} else {
				break;		/* no body expected */
			}
		}
		n = read(fd, req + len, sizeof(req) - 1 - len);
		if (n <= 0)
			break;
		len += (size_t)n;
		req[len] = '\0';
		for (i = 0; !got_head && i + 3 < (int)len; i++) {
			if (req[i] == '\r' && req[i + 1] == '\n' &&
			    req[i + 2] == '\r' && req[i + 3] == '\n') {
				hdr_end = (size_t)i;
				got_head = 1;
				break;
			}
		}
	}
	if (!got_head)
		return;
	(*stub_count)++;
	if (sscanf(req, "%15s %127s", method, path) != 2)
		return;
	{
		size_t body_start = hdr_end + 4;
		size_t blen = len > body_start ? len - body_start : 0;

		/* cap the echoed body well below out[] so the snprintfs
		 * below can never overflow */
		if (blen > 1024)
			blen = 1024;
		memcpy(body, req + body_start, blen);
		body[blen] = '\0';

		if (!strcmp(path, "/ok")) {
			respond(fd, 200, "OK", "application/json", "{\"ok\":true}");
		} else if (!strcmp(path, "/plain")) {
			stub_write_all(fd,
				"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n"
				"Connection: close\r\n\r\nplain-til-eof",
				sizeof("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n"
				       "Connection: close\r\n\r\nplain-til-eof") - 1);
		} else if (!strcmp(path, "/chunked")) {
			const char chunked[] =
				"HTTP/1.1 200 OK\r\n"
				"Transfer-Encoding: chunked\r\n"
				"Connection: close\r\n\r\n"
				"5\r\nhello\r\n"
				"6\r\n world\r\n"
				"8\r\n! chunks\r\n"
				"0\r\n\r\n";

			stub_write_all(fd, chunked, sizeof(chunked) - 1);
		} else if (!strcmp(path, "/chunk-ovf")) {
			/* 2^64-1 declared size: strtoul saturates without
			 * failing, so the decoder's length arithmetic must
			 * reject it before any copy or growth step */
			respond_chunked_raw(fd,
				"ffffffffffffffff\r\nhello\r\n0\r\n\r\n");
		} else if (!strcmp(path, "/chunk-neg")) {
			/* strtoul() negates a leading '-' without ERANGE */
			respond_chunked_raw(fd, "-1\r\nhello\r\n0\r\n\r\n");
		} else if (!strcmp(path, "/echo")) {
			char out[4096];
			int n = 0;

			n += snprintf(out + n, sizeof(out) - (size_t)n,
				      "internal=%s\n",
				      stub_header(req, hdr_end, "x-kln-internal",
						  v, sizeof(v)) ? v : "MISSING");
			n += snprintf(out + n, sizeof(out) - (size_t)n,
				      "aid=%s\n",
				      stub_header(req, hdr_end, "x-kln-aid",
						  v, sizeof(v)) ? v : "MISSING");
			n += snprintf(out + n, sizeof(out) - (size_t)n,
				      "agent=%s\n",
				      stub_header(req, hdr_end, "x-kln-agent",
						  v, sizeof(v)) ? v : "MISSING");
			n += snprintf(out + n, sizeof(out) - (size_t)n,
				      "ctype=%s\n",
				      stub_header(req, hdr_end, "Content-Type",
						  v, sizeof(v)) ? v : "MISSING");
			n += snprintf(out + n, sizeof(out) - (size_t)n,
				      "clen=%s\n",
				      stub_header(req, hdr_end, "Content-Length",
						  v, sizeof(v)) ? v : "MISSING");
			snprintf(out + n, sizeof(out) - (size_t)n, "body=%s",
				 body);
			respond(fd, 200, "OK", "text/plain", out);
		} else if (!strcmp(path, "/status404")) {
			respond(fd, 404, "Not Found", "application/json",
				"{\"error\":{\"message\":\"not found\"}}");
		} else if (!strcmp(path, "/status500")) {
			respond(fd, 500, "Internal Server Error", "text/plain",
				"upstream exploded");
		} else if (!strcmp(path, "/slow")) {
			sleep(2);	/* client must hit its recv timeout */
			respond(fd, 200, "OK", "text/plain", "finally");
		} else if (!strcmp(path, "/count")) {
			char num[32];

			snprintf(num, sizeof(num), "%d", *stub_count);
			respond(fd, 200, "OK", "text/plain", num);
		} else if (!strcmp(path, "/healthz")) {
			respond(fd, 200, "OK", "application/json", "{\"ok\":true}");
		} else if (!strcmp(path, "/v1/models")) {
			respond(fd, 200, "OK", "application/json",
				"{\"object\":\"list\",\"data\":[]}");
		} else if (!strcmp(path, "/internal/usage?recent=8")) {
			/* the carrier must bound the row count itself */
			if (stub_header(req, hdr_end, "x-kln-internal", v,
					sizeof(v)) && v[0])
				respond(fd, 200, "OK", "application/json",
					usage_reply(*stub_usage_rows));
			else
				respond(fd, 401, "Unauthorized",
					"application/json",
					"{\"error\":\"internal token required\"}");
		} else if (!strcmp(path, "/rotate")) {
			/* a gateway that recreated its shared secret: only the
			 * current one is accepted */
			if (stub_header(req, hdr_end, "x-kln-internal", v,
					sizeof(v)) &&
			    !strcmp(v, "tok-rotated-new"))
				respond(fd, 200, "OK", "application/json",
					"{\"ok\":true}");
			else
				respond(fd, 401, "Unauthorized",
					"application/json",
					"{\"error\":\"invalid_key\"}");
		} else if (!strcmp(path, "/internal/usage")) {
			/* hits any regression that drops the recent parameter */
			respond(fd, 400, "Bad Request", "application/json",
				"{\"error\":\"stub serves /internal/usage "
				"only with ?recent=8\"}");
		} else if (!strcmp(path, "/reqid")) {
			respond_hdr(fd, 200, "OK", "application/json",
				    "x-kln-req-id", STUB_REQ_ID,
				    "{\"ok\":true}");
		} else if (!strcmp(path, "/reqid-junk")) {
			/* hostile header value: capture must sanitize to JSON-safe */
			respond_hdr(fd, 200, "OK", "application/json",
				    "x-kln-req-id", "req_abc\"; drop table--x",
				    "{\"ok\":true}");
		} else if (!strcmp(path, "/v1/chat/completions")) {
			if (!stub_header(req, hdr_end, "x-kln-internal", v,
					 sizeof(v)) || !v[0]) {
				respond(fd, 401, "Unauthorized",
					"application/json",
					"{\"error\":{\"message\":\"no internal token\"}}");
			} else if (has(body, "failme")) {
				respond_hdr(fd, 429, "Too Many Requests",
					"application/json",
					"x-kln-req-id", STUB_REQ_ID,
					"{\"error\":{\"type\":\"rate_limited\","
					"\"message\":\"slow down\"}}");
			} else {
				respond_hdr(fd, 200, "OK", "application/json",
					"x-kln-req-id", STUB_REQ_ID,
					"{\"choices\":[{\"message\":"
					"\"role\":\"assistant\","
					"\"content\":\"pong\"}}]}");
			}
		} else {
			respond(fd, 404, "Not Found", "text/plain", "no route");
		}
	}
}

static int stub_run(int portpipe_w)
{
	struct sockaddr_in sa;
	int lfd = -1, port = 0, p, one = 1;

	signal(SIGPIPE, SIG_IGN);
	signal(SIGCHLD, SIG_IGN);
	setsid();			/* own group: kill(-pid) reaps workers */
	for (p = 18481; p <= 18490; p++) {
		lfd = socket(AF_INET, SOCK_STREAM, 0);
		if (lfd < 0)
			continue;
		setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
		memset(&sa, 0, sizeof(sa));
		sa.sin_family = AF_INET;
		sa.sin_port = htons((unsigned short)p);
		inet_pton(AF_INET, "127.0.0.1", &sa.sin_addr);
		if (bind(lfd, (struct sockaddr *)&sa, sizeof(sa)) == 0) {
			port = p;
			break;
		}
		close(lfd);
	}
	(void)write(portpipe_w, &port, sizeof(port));
	if (!port)
		_exit(1);
	if (listen(lfd, 16) < 0)
		_exit(1);
	for (;;) {
		int cfd = accept(lfd, NULL, NULL);

		if (cfd < 0) {
			if (errno == EINTR)
				continue;
			_exit(1);
		}
		if (fork() == 0) {
			close(lfd);
			stub_serve_conn(cfd);
			close(cfd);
			_exit(0);
		}
		close(cfd);
	}
}

static int stub_start(void)
{
	int pipefd[2], port = 0;

	if (pipe(pipefd) < 0) {
		perror("pipe");
		return -1;
	}
	stub_count = mmap(NULL, sizeof(int), PROT_READ | PROT_WRITE,
			  MAP_SHARED | MAP_ANONYMOUS, -1, 0);
	if (stub_count == MAP_FAILED) {
		perror("mmap");
		return -1;
	}
	*stub_count = 0;
	stub_usage_rows = mmap(NULL, sizeof(int), PROT_READ | PROT_WRITE,
			       MAP_SHARED | MAP_ANONYMOUS, -1, 0);
	if (stub_usage_rows == MAP_FAILED) {
		perror("mmap");
		return -1;
	}
	*stub_usage_rows = 0;
	stub_pid = fork();
	if (stub_pid < 0) {
		perror("fork");
		return -1;
	}
	if (stub_pid == 0) {
		close(pipefd[0]);
		stub_run(pipefd[1]);
		_exit(1);
	}
	close(pipefd[1]);
	if (read(pipefd[0], &port, sizeof(port)) != (ssize_t)sizeof(port) ||
	    !port) {
		fprintf(stderr, "stub failed to bind 18481-18490\n");
		return -1;
	}
	close(pipefd[0]);
	return port;
}

static void stub_stop(void)
{
	if (stub_pid > 0)
		kill(-stub_pid, SIGKILL);	/* group: workers included */
	if (stub_pid > 0)
		waitpid(stub_pid, NULL, 0);
}

/* ------------------------------------------------------------------ */
/* test helpers                                                        */

static int stub_port;

/* point gw at the stub with a fixed token (no file loading) */
static void gw_to_stub(int use_token)
{
	memset(&gw, 0, sizeof(gw));
	gw.port = stub_port;
	if (use_token)
		strcpy(gw.token, "unit-test-token");
	gw.token_loaded = 1;	/* never try to load a token file here */
}

static int fwd_get(const char *path, int tmo, struct fwd_result *r)
{
	return fwd_request("GET", "127.0.0.1", stub_port, path, NULL, 0,
			   NULL, NULL, 0, tmo, r);
}

/* ------------------------------------------------------------------ */
/* 1. fwd layer against the stub                                       */

static void suite_fwd(void)
{
	struct fwd_result r;

	printf("--- fwd: basics\n");
	check(fwd_get("/ok", 5000, &r) == 0 && r.status == 200 &&
	      r.body_len == strlen("{\"ok\":true}") &&
	      !strcmp(r.body, "{\"ok\":true}") && !r.error[0],
	      "GET /ok: status 200, exact body, Content-Length framing");
	fwd_result_free(&r);

	check(fwd_get("/plain", 5000, &r) == 0 && r.status == 200 &&
	      !strcmp(r.body, "plain-til-eof"),
	      "GET /plain: body read to EOF (no Content-Length)");
	fwd_result_free(&r);

	check(fwd_get("/chunked", 5000, &r) == 0 && r.status == 200 &&
	      !strcmp(r.body, "hello world! chunks"),
	      "GET /chunked: chunked body reassembled");
	fwd_result_free(&r);

	/* hostile loopback server: the size line must never reach the
	 * length arithmetic as a wrapping value (a buggy decoder here
	 * crashes this test process instead of printing FAIL) */
	check(fwd_get("/chunk-ovf", 5000, &r) < 0 && r.status == 0 &&
	      r.body == NULL && has(r.error, "malformed"),
	      "GET /chunk-ovf: ffffffffffffffff chunk size rejected, no overflow");
	fwd_result_free(&r);

	check(fwd_get("/chunk-neg", 5000, &r) < 0 && r.status == 0 &&
	      r.body == NULL && has(r.error, "malformed"),
	      "GET /chunk-neg: negative chunk size rejected");
	fwd_result_free(&r);

	check(fwd_get("/status404", 5000, &r) == 0 && r.status == 404 &&
	      has(r.body, "not found"),
	      "GET /status404: error status + body surface");
	fwd_result_free(&r);

	printf("--- fwd: POST + identity headers\n");
	{
		const char *hn[] = { "x-kln-internal", "x-kln-aid",
				     "x-kln-agent", "Content-Type" };
		const char *hv[] = { "testtoken-abc123", "4242",
				     "sys.llm-caller", "application/json" };
		const char *payload =
			"{\"model\":\"m1\",\"messages\":[]}";
		char clen[32], btag[128];
		int ok, rc;

		snprintf(clen, sizeof(clen), "clen=%zu", strlen(payload));
		snprintf(btag, sizeof(btag), "body=%s", payload);
		rc = fwd_request("POST", "127.0.0.1", stub_port, "/echo",
				 payload, strlen(payload), hn, hv, 4,
				 5000, &r);
		ok = rc == 0 && r.status == 200 &&
		     has(r.body, "internal=testtoken-abc123") &&
		     has(r.body, "aid=4242") &&
		     has(r.body, "agent=sys.llm-caller") &&
		     has(r.body, "ctype=application/json") &&
		     has(r.body, clen) && has(r.body, btag);
		check(ok, "POST /echo: headers + byte-identical body");
		fwd_result_free(&r);
	}

	printf("--- fwd: x-kln-req-id capture\n");
	check(fwd_get("/reqid", 5000, &r) == 0 && r.status == 200 &&
	      !strcmp(r.req_id, STUB_REQ_ID),
	      "GET /reqid: x-kln-req-id captured verbatim");
	fwd_result_free(&r);

	check(fwd_get("/ok", 5000, &r) == 0 && r.status == 200 &&
	      !r.req_id[0],
	      "GET /ok: no header -> empty req_id (nothing correlates)");
	fwd_result_free(&r);

	check(fwd_get("/reqid-junk", 5000, &r) == 0 && r.status == 200 &&
	      !strcmp(r.req_id, "req_abcdroptable--x"),
	      "hostile header value sanitized to [A-Za-z0-9_.-]");
	fwd_result_free(&r);

	printf("--- fwd: timeout\n");
	{
		time_t t0 = time(NULL);

		check(fwd_get("/slow", 300, &r) < 0 && r.status == 0 &&
		      has(r.error, "timeout"),
		      "GET /slow with 300ms timeout: recv timeout");
		fwd_result_free(&r);
		check(time(NULL) - t0 < 2, "timeout fired quickly");
	}

	printf("--- fwd: result contract on validation failure\n");
	{
		struct fwd_result e;

		/* prefilled with garbage: a rejected request must still hand
		 * back the zeroed result fwd.h promises (status 0, no stale
		 * body pointer), plus the error text */
		memset(&e, 0xa5, sizeof(e));
		check(fwd_request("BAD METHOD", "127.0.0.1", stub_port, "/ok",
				  NULL, 0, NULL, NULL, 0, 5000, &e) < 0 &&
		      e.status == 0 && e.body == NULL && !e.req_id[0] &&
		      e.error[0],
		      "validation failure: result zeroed first (fwd.h contract)");
		fwd_result_free(&e);
	}

	printf("--- fwd: header injection + validation\n");
	{
		const char *hn[] = { "x-kln-internal", "Host",
				     "Good-Header", "Bad Name" };
		const char *hv[] = { "abc\r\nx-evil: 1", "evil.example",
				     "fine", "x" };
		int c1 = -1, c2 = -1, rc = 0;
		struct fwd_result e;

		/* baseline request count (assign first: check() args may be
		 * evaluated before the condition) */
		if (fwd_get("/count", 5000, &e) == 0)
			sscanf(e.body, "%d", &c1);
		fwd_result_free(&e);
		check(c1 >= 0, "baseline /count = %d", c1);

		rc |= fwd_request("GET", "127.0.0.1", stub_port, "/ok",
				  NULL, 0, hn, hv, 1, 5000, &e) == 0;
		fwd_result_free(&e);		/* value with CR/LF */
		rc |= fwd_request("GET", "127.0.0.1", stub_port, "/ok\r\nX: 1",
				  NULL, 0, NULL, NULL, 0, 5000, &e) == 0;
		fwd_result_free(&e);		/* CRLF in path */
		rc |= fwd_request("GET /x", "127.0.0.1", stub_port, "/ok",
				  NULL, 0, NULL, NULL, 0, 5000, &e) == 0;
		fwd_result_free(&e);		/* space in method */
		rc |= fwd_request("GET", "127.0.0.1", stub_port, "/ok",
				  NULL, 0, &hn[1], &hv[1], 1, 5000, &e) == 0;
		fwd_result_free(&e);		/* Host override */
		rc |= fwd_request("GET", "127.0.0.1", stub_port, "/ok",
				  NULL, 0, &hn[3], &hv[3], 1, 5000, &e) == 0;
		fwd_result_free(&e);		/* space in header name */
		check(rc == 0, "all malformed requests rejected client-side");

		if (fwd_get("/count", 5000, &e) == 0)
			sscanf(e.body, "%d", &c2);
		fwd_result_free(&e);
		check(c2 == c1 + 1,
		      "no rejected request reached the stub (%d -> %d)",
		      c1, c2);
	}

	printf("--- fwd: loopback-only + refused\n");
	{
		struct fwd_result e;

		check(fwd_request("GET", "localhost", stub_port, "/ok", NULL,
				  0, NULL, NULL, 0, 5000, &e) < 0 &&
		      has(e.error, "loopback"),
		      "host 'localhost' refused (only 127.0.0.1)");
		fwd_result_free(&e);
		check(fwd_request("GET", "10.0.0.1", 80, "/ok", NULL, 0,
				  NULL, NULL, 0, 5000, &e) < 0 &&
		      has(e.error, "loopback"),
		      "host '10.0.0.1' refused");
		fwd_result_free(&e);
	}
	{
		struct sockaddr_in sa;
		socklen_t sl = sizeof(sa);
		int fd = socket(AF_INET, SOCK_STREAM, 0), p;
		struct fwd_result e;

		memset(&sa, 0, sizeof(sa));
		sa.sin_family = AF_INET;
		sa.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
		sa.sin_port = 0;
		if (bind(fd, (struct sockaddr *)&sa, sizeof(sa)) == 0 &&
		    getsockname(fd, (struct sockaddr *)&sa, &sl) == 0) {
			p = ntohs(sa.sin_port);
			close(fd);
			check(fwd_request("GET", "127.0.0.1", p, "/ok", NULL,
					  0, NULL, NULL, 0, 2000, &e) < 0 &&
			      e.status == 0 && e.error[0] &&
			      has(e.error, "connect"),
			      "connection refused -> transport error");
			fwd_result_free(&e);
		} else {
			close(fd);
			check(0, "could not allocate a probe port");
		}
	}
}

/* ------------------------------------------------------------------ */
/* 2. reply shaping + token loading (pure logic)                       */

static void suite_shape(void)
{
	char out[ACB_REQ_MAX];
	struct fwd_result r;

	printf("--- shape_reply\n");
	memset(&r, 0, sizeof(r));
	strcpy(r.error, "connect 127.0.0.1:1: Connection refused");
	shape_reply(&r, out, sizeof(out));
	check(has(out, "gateway_unreachable") &&
	      has(out, "\"gateway_status\":0"),
	      "transport error envelope: %s", out);

	r.status = 401;
	r.body = strdup("{\"error\":\"internal token required\"}");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out,
		      "{\"error\":\"internal token required\",\"gateway_status\":401}"),
	      "non-2xx JSON object spliced with gateway_status");
	free(r.body);

	r.status = 500;
	r.body = strdup("upstream exploded");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(has(out, "\"gateway_status\":500") &&
	      has(out, "upstream exploded"),
	      "non-2xx non-JSON body escaped into error envelope");
	free(r.body);

	r.status = 503;
	r.body = strdup("{}");
	r.body_len = 2;
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "{\"gateway_status\":503}"), "empty JSON object");
	free(r.body);

	r.status = 502;
	r.body = strdup("{\"error\":{\"x\":1}}  \n");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "{\"error\":{\"x\":1},\"gateway_status\":502}"),
	      "trailing whitespace trimmed before splicing");
	free(r.body);

	r.status = 200;
	r.body = malloc(5000);
	memset(r.body, 'a', 5000);
	r.body_len = 5000;
	shape_reply(&r, out, sizeof(out));
	check(has(out, "agentfs_limit") &&
	      has(out, "\"gateway_status\":200") && strlen(out) < 4000,
	      "oversized 2xx -> agentfs_limit envelope (no truncation)");
	free(r.body);

	r.status = 200;
	r.body = strdup("plain-ok");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "plain-ok"), "2xx small body verbatim");
	free(r.body);
	memset(&r, 0, sizeof(r));

	printf("--- shape_reply: gateway_req_id\n");
	strcpy(r.req_id, STUB_REQ_ID);

	r.status = 200;
	r.body = strdup("{\"choices\":[{}]}");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "{\"choices\":[{}],\"gateway_req_id\":\"" STUB_REQ_ID "\"}"),
	      "2xx JSON object body spliced with gateway_req_id");
	free(r.body);

	r.body = strdup("plain-ok");	/* non-object: nothing to splice into */
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "plain-ok"),
	      "2xx non-object body stays verbatim despite id");
	free(r.body);

	/* exact fit: inner + rid suffix + '}' lands on cap-1 */
	r.body = malloc(4055);
	memset(r.body, 'a', 4055);
	r.body[0] = '{';
	r.body[4054] = '}';
	r.body_len = 4055;
	shape_reply(&r, out, sizeof(out));
	check(out[0] == '{' && has(out, STUB_REQ_ID) && strlen(out) == 4095,
	      "2xx object splice boundary: id fits exactly at the cap");
	free(r.body);

	/* one byte more and the splice cannot fit: id wins, content degrades */
	r.body = malloc(4095);
	memset(r.body, 'a', 4095);
	r.body[0] = '{';
	r.body[4094] = '}';
	r.body_len = 4095;
	shape_reply(&r, out, sizeof(out));
	check(has(out, "agentfs_limit") && has(out, STUB_REQ_ID),
	      "2xx object with no splice room: agentfs_limit envelope carries the id");
	free(r.body);

	r.status = 429;
	r.body = strdup("{\"error\":{\"type\":\"rate_limited\"}}");
	r.body_len = strlen(r.body);
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "{\"error\":{\"type\":\"rate_limited\"},"
			   "\"gateway_status\":429,"
			   "\"gateway_req_id\":\"" STUB_REQ_ID "\"}"),
	      "non-2xx object: gateway_status and gateway_req_id together");
	free(r.body);

	r.status = 503;
	r.body = strdup("{}");
	r.body_len = 2;
	shape_reply(&r, out, sizeof(out));
	check(!strcmp(out, "{\"gateway_status\":503,"
			   "\"gateway_req_id\":\"" STUB_REQ_ID "\"}"),
	      "empty object error: id present");
	free(r.body);
	memset(&r, 0, sizeof(r));

	printf("--- json_escape\n");
	{
		char eb[64];
		const char *in = "a\"b\\c\nd\x01z";

		json_escape(eb, sizeof(eb), in, strlen(in));
		check(!strcmp(eb, "a\\\"b\\\\c\\nd\\u0001z"),
		      "quotes/backslash/newline/control escaped: %s", eb);
	}

	printf("--- token file loading\n");
	{
		char path[] = "/tmp/sysagent_llm_test_tokenXXXXXX";
		int fd = mkstemp(path);
		FILE *tf;
		int saved;
		char logbuf[4096];

		check(fd >= 0, "mkstemp token file");
		if (fd < 0)
			return;
		write(fd, "tok123\n", 7);	/* trailing newline must be trimmed */
		fchmod(fd, 0600);
		close(fd);

		memset(&gw, 0, sizeof(gw));
		strcpy(gw.token_file, path);
		token_ensure();
		check(gw.token_loaded == 1 && !strcmp(gw.token, "tok123"),
		      "0600 token file loaded, trailing newline trimmed");

		/* missing file: warn once, stay unloaded, retry later */
		tf = tmpfile();
		saved = dup(2);
		fflush(stderr);
		dup2(fileno(tf), 2);
		memset(&gw, 0, sizeof(gw));
		strcpy(gw.token_file, "/nonexistent/token");
		token_ensure();
		fflush(stderr);
		dup2(saved, 2);
		close(saved);
		rewind(tf);
		logbuf[read(fileno(tf), logbuf, sizeof(logbuf) - 1)] = '\0';
		check(gw.token_loaded == 0 && has(logbuf, "retrying"),
		      "missing token file: warning + retry-later semantics");

		/* wrong mode: warn but still load */
		chmod(path, 0644);
		tf = tmpfile();
		saved = dup(2);
		fflush(stderr);
		dup2(fileno(tf), 2);
		memset(&gw, 0, sizeof(gw));
		strcpy(gw.token_file, path);
		token_ensure();
		fflush(stderr);
		dup2(saved, 2);
		close(saved);
		rewind(tf);
		logbuf[read(fileno(tf), logbuf, sizeof(logbuf) - 1)] = '\0';
		check(gw.token_loaded == 1 && !strcmp(gw.token, "tok123") &&
		      has(logbuf, "not 0600"),
		      "0644 token file: warned, still loaded");

		/* control characters: never usable as a header value */
		fd = open(path, O_WRONLY | O_TRUNC);
		write(fd, "bad\x01token\n", 9);
		close(fd);
		chmod(path, 0600);
		tf = tmpfile();
		saved = dup(2);
		fflush(stderr);
		dup2(fileno(tf), 2);
		memset(&gw, 0, sizeof(gw));
		strcpy(gw.token_file, path);
		token_ensure();
		fflush(stderr);
		dup2(saved, 2);
		close(saved);
		rewind(tf);
		logbuf[read(fileno(tf), logbuf, sizeof(logbuf) - 1)] = '\0';
		check(gw.token_loaded == 0 && has(logbuf, "control"),
		      "control chars in token file -> ignored");
		unlink(path);
	}
}

/* ------------------------------------------------------------------ */
/* 3. skill handlers end-to-end vs the stub                            */

static void suite_skills(void)
{
	char out[ACB_REQ_MAX];
	const char *req = "{\"model\":\"m1\",\"messages\":"
			  "[{\"role\":\"user\",\"content\":\"hi\"}]}";
	int n;

	printf("--- skill handlers vs stub\n");
	gw_to_stub(1);

	/* llmgwd recreates its token file on every start.  A 401 with a
	 * cached token the file no longer holds makes the carrier re-read the
	 * file and repeat the request once; with an unchanged token the 401
	 * is the gateway's answer and nothing is repeated. */
	{
		char path[] = "/tmp/sysagent_llm_rot_tokenXXXXXX";
		struct fwd_result r;
		int fd = mkstemp(path), c1;

		check(fd >= 0, "mkstemp rotation token file");
		write(fd, "tok-rotated-new\n", sizeof("tok-rotated-new\n") - 1);
		close(fd);
		memset(&gw, 0, sizeof(gw));
		gw.port = stub_port;
		strcpy(gw.token_file, path);
		strcpy(gw.token, "tok-stale");
		gw.token_loaded = 1;
		c1 = *stub_count;
		memset(&r, 0, sizeof(r));
		n = gw_call("GET", "/rotate", NULL, NULL, 0, 0, &r);
		check(n == 0 && r.status == 200 &&
		      !strcmp(gw.token, "tok-rotated-new") &&
		      *stub_count == c1 + 2,
		      "rotated token: file re-read, request repeated once");
		fwd_result_free(&r);

		fd = open(path, O_WRONLY | O_TRUNC);
		write(fd, "tok-stale\n", sizeof("tok-stale\n") - 1);
		close(fd);
		/* the cache already holds what the file holds */
		strcpy(gw.token, "tok-stale");
		c1 = *stub_count;
		memset(&r, 0, sizeof(r));
		n = gw_call("GET", "/rotate", NULL, NULL, 0, 0, &r);
		check(n == 0 && r.status == 401 && *stub_count == c1 + 1,
		      "unchanged token: 401 is final, no second request");
		fwd_result_free(&r);
		unlink(path);
	}
	gw_to_stub(1);

	n = skill_health(out, sizeof(out), NULL, 0, 0);
	check(n == (int)strlen("{\"ok\":true}") &&
	      !strcmp(out, "{\"ok\":true}"), "health: verbatim body");

	n = skill_models(out, sizeof(out), NULL, 0, 0);
	check(has(out, "\"object\":\"list\"") && !has(out, "gateway_req_id"),
	      "models: verbatim body, no id (no usage row correlates)");

	n = skill_usage(out, sizeof(out), NULL, 0, 4242);
	check(has(out, "since") && !has(out, "gateway_status") &&
	      !has(out, "gateway_req_id"),
	      "usage with token: 200 body verbatim");

	n = skill_chat(out, sizeof(out), req, strlen(req), 4242);
	check(has(out, "pong") && !has(out, "gateway_status") &&
	      has(out, "\"gateway_req_id\":\"" STUB_REQ_ID "\""),
	      "chat 2xx: body + gateway_req_id spliced in");

	n = skill_chat(out, sizeof(out), "{\"model\":\"failme\"}",
		      strlen("{\"model\":\"failme\"}"), 7);
	check(!strcmp(out,
		      "{\"error\":{\"type\":\"rate_limited\",\"message\":"
		      "\"slow down\"},\"gateway_status\":429,"
		      "\"gateway_req_id\":\"" STUB_REQ_ID "\"}"),
	      "chat non-2xx JSON: {\"error\":...,\"gateway_status\","
	      "\"gateway_req_id\"}");

	gw_to_stub(0);			/* no token -> no internal header */
	n = skill_usage(out, sizeof(out), NULL, 0, 0);
	check(!strcmp(out,
		      "{\"error\":\"internal token required\","
		      "\"gateway_status\":401}"),
	      "usage without token: wrapped 401");

	n = skill_chat(out, sizeof(out), req, strlen(req), 0);
	check(has(out, "\"gateway_status\":401"),
	      "chat without token: wrapped 401");

	n = skill_chat(out, sizeof(out), "not json", 8, 0);
	check(has(out, "invalid_request") && has(out, "\"gateway_status\":0"),
	      "chat with non-JSON payload: local invalid_request");
}

/* ------------------------------------------------------------------ */
/* 4. usage reply trimming                                             */

static void suite_usage_trim(void)
{
	char out[ACB_REQ_MAX];
	struct fwd_result r;
	const char *full;
	int n;

	printf("--- usage_trim_recent: direct\n");
	memset(&r, 0, sizeof(r));

	/* already within the cap: the body must come through untouched */
	full = usage_reply(5);
	r.body = strdup(full);
	r.body_len = strlen(full);
	usage_trim_recent(&r, ACB_REQ_MAX);
	check(r.body_len == strlen(full) && !strcmp(r.body, full),
	      "reply within the cap: body untouched (%zu bytes)",
	      r.body_len);
	free(r.body);

	/* oversized: whole rows dropped from the tail of "recent", the
	 * document itself left intact */
	full = usage_reply(40);
	r.body = strdup(full);
	r.body_len = strlen(full);
	usage_trim_recent(&r, ACB_REQ_MAX);
	check(r.body_len < strlen(full) && balanced(r.body) &&
	      r.body[r.body_len - 1] == '}' && has(r.body, "\"since\":"),
	      "oversized usage reply: trimmed to valid JSON, tail members kept");
	check(count_occ(r.body, "\"ReqID\":\"req_") > 0 &&
	      count_occ(r.body, "\"ReqID\":\"req_") < 40,
	      "trimmed reply keeps whole rows only (%d of 40 kept)",
	      count_occ(r.body, "\"ReqID\":\"req_"));
	free(r.body);

	/* a stamped request id must reserve splice room: the trimmed body
	 * stays under the reduced budget (equal row counts are fine — one
	 * row is longer than the reserved room, the headroom just grows) */
	{
		int plain_rows, rid_rows;
		size_t plain_len, rid_len;

		full = usage_reply(40);
		r.body = strdup(full);
		r.body_len = strlen(full);
		usage_trim_recent(&r, ACB_REQ_MAX);
		plain_rows = count_occ(r.body, "\"ReqID\":\"req_");
		plain_len = r.body_len;
		free(r.body);

		memset(&r, 0, sizeof(r));
		strcpy(r.req_id, STUB_REQ_ID);
		r.body = strdup(full);
		r.body_len = strlen(full);
		usage_trim_recent(&r, ACB_REQ_MAX);
		rid_rows = count_occ(r.body, "\"ReqID\":\"req_");
		rid_len = r.body_len;
		check(rid_rows > 0 && rid_len <= plain_len &&
		      rid_len <= ACB_REQ_MAX - 1 -
		      strlen(",\"gateway_req_id\":\"\"") - strlen(STUB_REQ_ID) &&
		      balanced(r.body),
		      "stamped request id reserves splice room "
		      "(%d rows, %zu bytes; without id %zu)",
		      rid_rows, rid_len, plain_len);
		free(r.body);
	}

	/* aggregates alone exceed the cap: no row count can fix it, so the
	 * body must come through untouched for shape_reply() to turn it
	 * into the agentfs_limit envelope */
	full = usage_reply(USAGE_ROWS_HUGE_AGGS);
	r.body = strdup(full);
	r.body_len = strlen(full);
	usage_trim_recent(&r, ACB_REQ_MAX);
	check(r.body_len == strlen(full) && !strcmp(r.body, full),
	      "aggregates alone exceed the cap: body left for the envelope");
	free(r.body);

	/* bodies the row scanner cannot vouch for stay untouched */
	r.body = strdup("{\"pad\":\"");
	r.body_len = strlen(r.body);
	usage_trim_recent(&r, ACB_REQ_MAX);
	check(r.body_len == 8 && !strcmp(r.body, "{\"pad\":\""),
	      "unterminated document: untouched");
	free(r.body);

	{
		static char big[8192];
		size_t m = 0;

		m += (size_t)snprintf(big + m, sizeof(big) - m, "{\"pad\":\"");
		memset(big + m, 'x', 4200);
		m += 4200;
		m += (size_t)snprintf(big + m, sizeof(big) - m,
				      "\",\"recent\":{\"not\":\"an array\"}}");
		r.body = strdup(big);
		r.body_len = m;
		usage_trim_recent(&r, ACB_REQ_MAX);
		check(r.body_len == m && !strcmp(r.body, big),
		      "\"recent\" not an array: untouched");
		free(r.body);
	}

	printf("--- skill_usage: trimming end-to-end vs the stub\n");
	gw_to_stub(1);
	*stub_usage_rows = 40;
	n = skill_usage(out, sizeof(out), NULL, 0, 4242);
	check(n > 0 && n < (int)sizeof(out) && balanced(out) &&
	      has(out, "\"recent\":[") && has(out, "\"since\":"),
	      "usage with 40 stub rows: reply fits and stays valid JSON");
	check(count_occ(out, "\"ReqID\":\"req_") >= 1 &&
	      count_occ(out, "\"ReqID\":\"req_") < 40,
	      "end-to-end trim keeps %d whole rows of 40",
	      count_occ(out, "\"ReqID\":\"req_"));

	*stub_usage_rows = 0;
	n = skill_usage(out, sizeof(out), NULL, 0, 4242);
	check(n > 0 && has(out, "\"recent\":[]") && has(out, "\"since\":") &&
	      !has(out, "gateway_status"),
	      "usage with 0 rows: reply verbatim");
}

/* ------------------------------------------------------------------ */
/* probe mode: vs a live llmgwd (test_e2e.sh)                          */

static int probe_mode(const char *hostport, const char *token,
		      const char *model)
{
	char url[128], out[ACB_REQ_MAX];
	char saved[256];
	int i, n;

	snprintf(url, sizeof(url), "http://%s", hostport);
	if (gw_parse_base(url) < 0)
		return 2;

	/* inject the token directly instead of a file */
	snprintf(gw.token, sizeof(gw.token), "%s", token);
	gw.token_loaded = 1;
	strcpy(saved, gw.token);

	/* wait for llmgwd to come up (up to ~10s) */
	for (i = 0; i < 100; i++) {
		n = skill_health(out, sizeof(out), NULL, 0, 0);
		if (n > 0 && has(out, "\"ok\""))
			break;
		usleep(100000);
	}
	check(i < 100, "healthz: 200 {\"ok\":true} (after %d retries)", i);

	n = skill_models(out, sizeof(out), NULL, 0, 0);
	check(n > 0 && out[0] == '{' && has(out, "\"object\":\"list\""),
	      "models: 200 JSON list body");

	n = skill_usage(out, sizeof(out), NULL, 0, 0);
	check(n > 0 && out[0] == '{' && has(out, "\"since\""),
	      "usage with internal token: 200 JSON");

	/* negative control: stripping the token must yield a wrapped 401 */
	gw.token[0] = '\0';
	n = skill_usage(out, sizeof(out), NULL, 0, 0);
	check(has(out, "\"gateway_status\":401"),
	      "usage without token: wrapped 401 (x-kln-internal is real)");
	strcpy(gw.token, saved);

	if (model) {
		char req[512];

		snprintf(req, sizeof(req),
			 "{\"model\":\"%s\",\"messages\":[{\"role\":\"user\","
			 "\"content\":\"ping\"}],\"max_tokens\":8}", model);
		n = skill_chat(out, sizeof(out), req, strlen(req), 12345);
		if (has(out, "\"choices\"")) {
			const char *rid = strstr(out, "\"gateway_req_id\":\"");

			check(rid && !strncmp(rid + 18, "req_", 4),
			      "chat via internal auth: live completion + "
			      "gateway_req_id correlates (%s)",
			      rid ? rid + 18 : "missing");
		} else {
			const char *gs = strstr(out, "\"gateway_status\":");
			int code = gs ? atoi(gs + 17) : 0;

			check(gs && code >= 400 && out[0] == '{',
			      "chat via internal auth: upstream failure "
			      "wrapped as {error,gateway_status:%d}", code);
		}
	}

	printf("probe: %d checks, %d failures\n", checks, failures);
	return failures ? 1 : 0;
}

int main(int argc, char **argv)
{
	if (argc >= 4 && !strcmp(argv[1], "--probe"))
		return probe_mode(argv[2], argv[3], argc > 4 ? argv[4] : NULL);
	if (argc != 1) {
		fprintf(stderr,
			"usage: test_fwd [--probe HOST:PORT TOKEN [MODEL]]\n");
		return 2;
	}

	stub_port = stub_start();
	if (stub_port < 0)
		return 1;
	printf("stub listening on 127.0.0.1:%d\n", stub_port);

	suite_fwd();
	suite_shape();
	suite_skills();
	suite_usage_trim();

	stub_stop();
	printf("%d checks, %d failures\n", checks, failures);
	return failures ? 1 : 0;
}
