// SPDX-License-Identifier: Apache-2.0
/*
 * sysagent_llm — the sys.llm skill carrier (Kleinia ACB).
 *
 * Registers the ACB agent "sys.llm" (class SYS) with four skills and
 * forwards each agentfs invoke to the local llmgwd daemon over plain
 * HTTP on 127.0.0.1, attaching the kernel-attested caller identity:
 *
 *   models  GET  {llmgw}/v1/models             reply = body verbatim
 *   chat    POST {llmgw}/v1/chat/completions   payload = OpenAI chat
 *          request JSON (model uses a gateway alias); 2xx JSON object
 *          replies carry the gateway's request id spliced in as
 *          "gateway_req_id" (the x-kln-req-id response header — agentfs
 *          replies have no headers), anything else comes back as
 *          {"error": {...}, "gateway_status": <code>[, "gateway_req_id"]},
 *          both correlating 1:1 with the gateway usage row
 *   usage   GET  {llmgw}/internal/usage?recent=8
 *                                     internal token required; asks the
 *          gateway for the 8 most recent call-log rows
 *   health  GET  {llmgw}/healthz               reply = body verbatim
 *
 * Every forwarded request carries:
 *   x-kln-internal: <token>  shared secret from --token-file; read again
 *                         (and the call repeated once) when the gateway
 *                         rejects it: llmgwd recreates the file on start
 *   x-kln-aid: <caller_aid>  from struct acb_recv (0 = unattached
 *                            caller, header omitted)
 *   x-kln-agent: sys.llm-caller
 *                            static label: the agentfs UAPI exposes the
 *                            caller AID but not the caller NAME
 *
 * agentfs replies are capped at ACB_REQ_MAX (4096) by the UAPI, so a
 * larger gateway response is returned as a JSON error envelope
 * ("agentfs_limit") instead of a silently truncated body. The usage reply
 * is the one exception: it also carries the gateway's aggregate maps, so it
 * is cut at row boundaries — whole rows dropped from the tail of its
 * "recent" array — until it fits (usage_trim_recent()); only when even an
 * empty array leaves it too large does it become the envelope.
 *
 * Usage:
 *   sysagent_llm [--llmgw http://127.0.0.1:8484]
 *                [--token-file /run/kleinia/llmgw/internal.token]
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <unistd.h>

#include "libagent.h"
#include "fwd.h"

#define AGENT_NAME		"sys.llm"
#define GW_HOST			"127.0.0.1"	/* enforced, loopback only */
#define DEFAULT_LLMGW		"http://127.0.0.1:8484"
#define DEFAULT_TOKEN_FILE	"/run/kleinia/llmgw/internal.token"
#define GW_CALLER_LABEL		"sys.llm-caller"
#define GW_TIMEOUT_MS		(30 * 1000)	/* per request, SO_RCVTIMEO */
#define CHAT_CTYPE		"application/json"

struct gw_cfg {
	int port;
	char token_file[380];
	char token[256];	/* trimmed secret; "" until loaded */
	int token_loaded;
};

static struct gw_cfg gw;
static int token_mode_warned, token_load_warned;

struct skill_def {
	const char *name;
	const char *schema;
	int (*fn)(char *out, size_t cap, const char *payload, size_t plen,
		  unsigned long long caller_aid);
};

/* ------------------------------------------------------------------ */
/* small helpers                                                       */

/* snprintf that returns the CLAMPED length (never past cap-1) */
static int snprintfc(char *out, size_t cap, const char *fmt, ...)
	__attribute__((format(printf, 3, 4)));
static int snprintfc(char *out, size_t cap, const char *fmt, ...)
{
	va_list ap;
	int n;

	va_start(ap, fmt);
	n = vsnprintf(out, cap, fmt, ap);
	va_end(ap);
	if (n < 0)
		return 0;
	if ((size_t)n >= cap)
		n = (int)cap - 1;
	return n;
}

/* JSON-escape s[0..len) into out; returns escaped length */
static size_t json_escape(char *out, size_t cap, const char *s, size_t len)
{
	size_t i, n = 0;

	for (i = 0; i < len; i++) {
		unsigned char c = (unsigned char)s[i];
		const char *rep = NULL;
		char ubuf[8];

		switch (c) {
		case '"':  rep = "\\\""; break;
		case '\\': rep = "\\\\"; break;
		case '\n': rep = "\\n"; break;
		case '\r': rep = "\\r"; break;
		case '\t': rep = "\\t"; break;
		case '\b': rep = "\\b"; break;
		case '\f': rep = "\\f"; break;
		default:
			if (c < 0x20 || c == 0x7f) {
				snprintf(ubuf, sizeof(ubuf), "\\u%04x", c);
				rep = ubuf;
			}
		}
		if (rep) {
			size_t rl = strlen(rep);

			if (n + rl + 1 > cap)
				break;
			memcpy(out + n, rep, rl);
			n += rl;
		} else {
			if (n + 2 > cap)
				break;
			out[n++] = (char)c;
		}
	}
	out[n] = '\0';
	return n;
}

/* ------------------------------------------------------------------ */
/* configuration: --llmgw base URL, --token-file                        */

/* accept exactly: http://127.0.0.1[:port][/] */
static int gw_parse_base(const char *url)
{
	const char *p, *colon, *slash;
	char host[64];
	int port = 80;

	if (strncmp(url, "http://", 7)) {
		fprintf(stderr,
			"error: --llmgw must start with http:// (no TLS): %s\n",
			url);
		return -1;
	}
	p = url + 7;
	colon = strchr(p, ':');
	slash = strchr(p, '/');
	if (colon && (!slash || colon < slash)) {
		char *endp;
		long v;

		if ((size_t)(colon - p) >= sizeof(host)) {
			fprintf(stderr, "error: host too long: %s\n", url);
			return -1;
		}
		memcpy(host, p, (size_t)(colon - p));
		host[colon - p] = '\0';
		v = strtol(colon + 1, &endp, 10);
		if (endp == colon + 1 || (*endp != '\0' && *endp != '/') ||
		    v < 1 || v > 65535) {
			fprintf(stderr, "error: bad port in %s\n", url);
			return -1;
		}
		port = (int)v;
	} else {
		size_t hlen = slash ? (size_t)(slash - p) : strlen(p);

		if (hlen >= sizeof(host)) {
			fprintf(stderr, "error: host too long: %s\n", url);
			return -1;
		}
		memcpy(host, p, hlen);
		host[hlen] = '\0';
	}
	if (strcmp(host, GW_HOST)) {
		fprintf(stderr,
			"error: --llmgw host must be %s (the carrier refuses "
			"non-loopback targets): %s\n", GW_HOST, host);
		return -1;
	}
	slash = strchr(p, '/');
	if (slash && slash[1] != '\0') {
		fprintf(stderr, "error: --llmgw must not contain a path: %s\n",
			url);
		return -1;
	}
	gw.port = port;
	return 0;
}

/* Read the shared secret and cache it.  A trailing newline is
 * trimmed; llmgwd-created token files have none, and a newline can
 * never be part of an HTTP header value.  Warn (but continue) when the
 * file is not 0600.  Retried on the next invoke until it succeeds, so
 * llmgwd may be started after the carrier. */
static void token_ensure(void)
{
	int fd;
	struct stat st;
	ssize_t n;
	size_t len;

	if (gw.token_loaded)
		return;
	fd = open(gw.token_file, O_RDONLY);
	if (fd < 0) {
		if (!token_load_warned) {
			fprintf(stderr,
				"[sysagent_llm] warning: token file %s: %s "
				"(chat/usage will be unauthorized; retrying "
				"on next invoke)\n",
				gw.token_file, strerror(errno));
			token_load_warned = 1;
		}
		return;
	}
	if (fstat(fd, &st) == 0 && (st.st_mode & 0777) != 0600 &&
	    !token_mode_warned) {
		fprintf(stderr,
			"[sysagent_llm] warning: %s mode is %04o, not 0600 — "
			"the llmgw shared secret should not be group/other "
			"readable\n",
			gw.token_file, (unsigned)(st.st_mode & 0777));
		token_mode_warned = 1;
	}
	n = read(fd, gw.token, sizeof(gw.token) - 1);
	close(fd);
	if (n <= 0) {
		if (!token_load_warned) {
			fprintf(stderr,
				"[sysagent_llm] warning: token file %s is empty\n",
				gw.token_file);
			token_load_warned = 1;
		}
		return;
	}
	gw.token[n] = '\0';
	len = (size_t)n;
	while (len && (gw.token[len - 1] == '\n' || gw.token[len - 1] == '\r' ||
		       gw.token[len - 1] == ' ' || gw.token[len - 1] == '\t'))
		len--;
	gw.token[len] = '\0';
	if (len == 0) {
		if (!token_load_warned) {
			fprintf(stderr,
				"[sysagent_llm] warning: token file %s has no token\n",
				gw.token_file);
			token_load_warned = 1;
		}
		return;
	}
	/* an HTTP header value must be printable: anything else would be
	 * either an injection attempt or a misconfigured file */
	for (n = 0; n < (ssize_t)len; n++) {
		unsigned char c = (unsigned char)gw.token[n];

		if (c < 0x20 || c == 0x7f) {
			fprintf(stderr,
				"[sysagent_llm] warning: %s contains control "
				"characters — ignoring token file\n",
				gw.token_file);
			gw.token[0] = '\0';
			return;
		}
	}
	gw.token_loaded = 1;
	token_load_warned = 0;
}

/* ------------------------------------------------------------------ */
/* gateway call                                                        */

/* llmgwd creates a fresh shared secret every time it starts (the token file
 * lives in a runtime directory), so a 401 on the internal credential may
 * only mean the gateway was restarted since the token was cached.  The file
 * is read again and the request repeated once when the secret changed; a
 * 401 with the current secret is the gateway's real answer. */
static int gw_call(const char *method, const char *path, const char *ctype,
		   const void *body, size_t body_len,
		   unsigned long long caller_aid, struct fwd_result *res)
{
	const char *hn[5], *hv[5];
	char aidbuf[32], prev[sizeof(gw.token)];
	int n = 0, rc;

	token_ensure();
	if (gw.token[0]) {
		hn[n] = "x-kln-internal";
		hv[n] = gw.token;
		n++;
	}
	if (caller_aid) {
		snprintf(aidbuf, sizeof(aidbuf), "%llu", caller_aid);
		hn[n] = "x-kln-aid";
		hv[n] = aidbuf;
		n++;
	}
	hn[n] = "x-kln-agent";
	hv[n] = GW_CALLER_LABEL;
	n++;
	if (ctype) {
		hn[n] = "Content-Type";
		hv[n] = ctype;
		n++;
	}
	rc = fwd_request(method, GW_HOST, gw.port, path, body, body_len,
			 hn, hv, n, GW_TIMEOUT_MS, res);
	if (rc != 0 || res->status != 401 || !gw.token_loaded)
		return rc;
	memcpy(prev, gw.token, sizeof(prev));
	gw.token_loaded = 0;
	token_ensure();
	if (!gw.token_loaded || !strcmp(prev, gw.token))
		return rc;
	/* a token was sent, so x-kln-internal is the first header */
	hv[0] = gw.token;
	fwd_result_free(res);
	return fwd_request(method, GW_HOST, gw.port, path, body, body_len,
			   hn, hv, n, GW_TIMEOUT_MS, res);
}

/* ------------------------------------------------------------------ */
/* reply shaping                                                       */

/* ,"gateway_req_id":"<x-kln-req-id>" as rendered by rid_suffix(); sized
 * for the longest request id the fwd layer keeps, so the fragment can
 * never be cut short (a truncated fragment would leave the reply's JSON
 * string unterminated) */
#define RID_SUFFIX_MAX \
	(sizeof(",\"gateway_req_id\":\"\"") + \
	 sizeof(((struct fwd_result *)0)->req_id))

/* Build the ,"gateway_req_id":"req_..." fragment spliced into JSON reply
 * objects whenever the gateway stamped a request id on its response. The
 * value correlates the agentfs reply with the gateway usage row: the
 * gateway's audit-log line carries the same id. Empty when the gateway
 * sent no id (transport failure, or an endpoint that writes no usage row,
 * e.g. models/usage/health). */
static void rid_suffix(const struct fwd_result *res, char *out, size_t cap)
{
	out[0] = '\0';
	if (res->req_id[0])
		snprintf(out, cap, ",\"gateway_req_id\":\"%s\"", res->req_id);
}

/* Shape one gateway exchange into an agentfs reply (cap = ACB_REQ_MAX).
 * A document is only ever returned whole: whenever the splices below would
 * not fit, the reply degrades to an error envelope instead of being cut
 * inside its JSON.
 *   transport failure          {"error":{"type":"gateway_unreachable",...},
 *                               "gateway_status":0}
 *   2xx JSON object, fits      body + "gateway_req_id" spliced in when the
 *                               gateway stamped one (agentfs replies have
 *                               no headers, so the id rides as a field;
 *                               when even this small splice would not
 *                               fit, the id wins and the reply becomes
 *                               agentfs_limit — "object 2xx ⇒ correlatable
 *                               id" has no silent exceptions)
 *   2xx, anything else, fits   body verbatim (non-object bodies, e.g. an
 *                               SSE stream transcript, have nothing to
 *                               splice into)
 *   2xx, too big               {"error":{"type":"agentfs_limit",...},
 *                               "gateway_status":<code>[,gateway_req_id]}
 *   non-2xx JSON object body   body + "gateway_status"[,gateway_req_id]
 *                               when that fits, else the agentfs_limit
 *                               envelope
 *   non-2xx anything else      {"error":{"message":...},
 *                               "gateway_status":N[,gateway_req_id]}
 */
static int shape_reply(const struct fwd_result *res, char *out, size_t cap)
{
	char rid[RID_SUFFIX_MAX];

	rid_suffix(res, rid, sizeof(rid));

	if (res->status == 0) {
		char ebuf[512];

		json_escape(ebuf, sizeof(ebuf), res->error, strlen(res->error));
		return snprintfc(out, cap,
				 "{\"error\":{\"type\":\"gateway_unreachable\","
				 "\"message\":\"%s\"},\"gateway_status\":0}",
				 ebuf);
	}

	if (res->status >= 200 && res->status < 300) {
		if (res->body_len < cap) {
			const char *b = res->body ? res->body : "";
			size_t s = 0, e = res->body_len;
			int is_obj;

			while (s < e && (b[s] == ' ' || b[s] == '\t' ||
					 b[s] == '\r' || b[s] == '\n'))
				s++;
			while (e > s && (b[e - 1] == ' ' || b[e - 1] == '\t' ||
					 b[e - 1] == '\r' || b[e - 1] == '\n'))
				e--;
			is_obj = (e > s + 2 && b[s] == '{' && b[e - 1] == '}');

			if (is_obj && rid[0]) {
				size_t inner = e - s - 1;	/* without '}' */

				if (inner + strlen(rid) + 1 <= cap - 1) {
					/* {"choices":...} ->
					 * {"choices":...,"gateway_req_id":...} */
					int n;

					memcpy(out, b + s, inner);
					n = (int)inner;
					n += snprintfc(out + n,
						       cap - (size_t)n,
						       "%s}", rid);
					return n;
				}
				/* splice would not fit: deterministic contract
				 * over marginal content */
				return snprintfc(out, cap,
						 "{\"error\":{\"type\":"
						 "\"agentfs_limit\","
						 "\"message\":\"gateway response of %zu bytes "
						 "exceeds the agentfs reply limit of %zu "
						 "bytes\"},\"gateway_status\":%d%s}",
						 res->body_len, cap - 1,
						 res->status, rid);
			}
			memcpy(out, res->body, res->body_len);
			out[res->body_len] = '\0';
			return (int)res->body_len;
		}
		return snprintfc(out, cap,
				 "{\"error\":{\"type\":\"agentfs_limit\","
				 "\"message\":\"gateway response of %zu bytes "
				 "exceeds the agentfs reply limit of %zu "
				 "bytes\"},\"gateway_status\":%d%s}",
				 res->body_len, cap - 1, res->status, rid);
	}

	{
		const char *b = res->body ? res->body : "";
		size_t blen = res->body ? res->body_len : 0;
		size_t s = 0, e = blen;
		int is_obj, empty_obj, fits, tl;
		char tail[32 + RID_SUFFIX_MAX];

		while (s < e && (b[s] == ' ' || b[s] == '\t' ||
				 b[s] == '\r' || b[s] == '\n'))
			s++;
		while (e > s && (b[e - 1] == ' ' || b[e - 1] == '\t' ||
				 b[e - 1] == '\r' || b[e - 1] == '\n'))
			e--;

		empty_obj = (e == s + 2 && b[s] == '{' && b[s + 1] == '}');
		is_obj = (e > s + 2 && b[s] == '{' && b[e - 1] == '}');

		/* ,"gateway_status":N[,"gateway_req_id":"..."]} — rendered
		 * on its own first, so the fit test below is exact: the
		 * document is either completed or handed to the agentfs_limit
		 * envelope, never cut part-way through the tail */
		tl = snprintf(tail, sizeof(tail), ",\"gateway_status\":%d%s}",
			      res->status, rid);
		fits = is_obj && (e - s) - 1 + (size_t)tl < cap;

		if (fits) {
			/* {"error": ...} -> {"error": ...,"gateway_status":N} */
			size_t inner = e - s - 1;	/* without closing '}' */

			memcpy(out, b + s, inner);	/* '{' ... inner */
			memcpy(out + inner, tail, (size_t)tl + 1);
			return (int)(inner + (size_t)tl);
		}
		if (empty_obj)
			/* "{}" has nothing to splice onto */
			return snprintfc(out, cap, "{\"gateway_status\":%d%s}",
					 res->status, rid);
		if (is_obj) {
			/* JSON object but too big to splice: keep it valid */
			return snprintfc(out, cap,
					 "{\"error\":{\"type\":"
					 "\"agentfs_limit\",\"message\":"
					 "\"gateway response of %zu bytes "
					 "exceeds the agentfs reply limit of "
					 "%zu bytes\"},\"gateway_status\":%d%s}",
					 res->body_len, cap - 1, res->status,
					 rid);
		}
		{
			char ebuf[512];

			json_escape(ebuf, sizeof(ebuf), b + s, e - s);
			return snprintfc(out, cap,
					 "{\"error\":{\"message\":\"%s\"},"
					 "\"gateway_status\":%d%s}",
					 ebuf, res->status, rid);
		}
	}
}

/* ------------------------------------------------------------------ */
/* usage reply trimming                                                */

/* call-log rows asked from the gateway (?recent=N). The reply also carries
 * the aggregate maps, so it can still outgrow the agentfs cap and is then
 * cut at row boundaries by usage_trim_recent(). */
#define USAGE_RECENT_ROWS	"8"
#define USAGE_RECENT_KEY	"recent"

static int json_is_ws(char c)
{
	return c == ' ' || c == '\t' || c == '\r' || c == '\n';
}

/* Skip the JSON string opening at s[i] (the quote); returns the index
 * just past its closing quote, or (size_t)-1 when the range ends inside
 * the string. */
static size_t json_skip_string(const char *s, size_t len, size_t i)
{
	for (i++; i < len; i++) {
		if (s[i] == '\\')
			i++;		/* the escaped byte cannot close it */
		else if (s[i] == '"')
			return i + 1;
	}
	return (size_t)-1;
}

/* Skip the JSON value starting at s[i]; returns the index just past it,
 * or (size_t)-1 when the range ends inside it. Bare tokens (numbers,
 * true/false/null) end at the next delimiter. */
static size_t json_skip_value(const char *s, size_t len, size_t i)
{
	size_t depth = 0;

	if (i >= len)
		return (size_t)-1;
	if (s[i] == '"')
		return json_skip_string(s, len, i);
	if (s[i] != '{' && s[i] != '[') {
		while (i < len && s[i] != ',' && s[i] != '}' && s[i] != ']' &&
		       !json_is_ws(s[i]))
			i++;
		return i;
	}
	for (; i < len; i++) {
		if (s[i] == '"') {
			i = json_skip_string(s, len, i);
			if (i == (size_t)-1)
				return i;
			i--;		/* the loop's i++ resumes past the quote */
		} else if (s[i] == '{' || s[i] == '[') {
			depth++;
		} else if (s[i] == '}' || s[i] == ']') {
			if (--depth == 0)
				return i + 1;
		}
	}
	return (size_t)-1;
}

/* Locate the top-level member named key whose value is an array in the
 * JSON object body[0..len): *arr_start receives the index of '[' and
 * *arr_end that of the matching ']'. Returns 0 when found, -1 otherwise
 * (not an object, no such member, value of another type, nesting left
 * open). */
static int json_find_array(const char *body, size_t len, const char *key,
			   size_t *arr_start, size_t *arr_end)
{
	size_t klen = strlen(key), s = 0, e = len, i;

	while (s < e && json_is_ws(body[s]))
		s++;
	while (e > s && json_is_ws(body[e - 1]))
		e--;
	if (e - s < 2 || body[s] != '{' || body[e - 1] != '}')
		return -1;
	i = s + 1;
	for (;;) {
		size_t ks, ke, vs, ve;

		while (i < e && json_is_ws(body[i]))
			i++;
		if (i >= e || body[i] != '"')
			return -1;	/* closed object: no such member */
		ks = i;
		ke = json_skip_string(body, e, i);
		if (ke == (size_t)-1)
			return -1;
		i = ke;
		while (i < e && json_is_ws(body[i]))
			i++;
		if (i >= e || body[i] != ':')
			return -1;
		i++;
		while (i < e && json_is_ws(body[i]))
			i++;
		vs = i;
		ve = json_skip_value(body, e, i);
		if (ve == (size_t)-1)
			return -1;
		if (ke - ks == klen + 2 && !memcmp(body + ks + 1, key, klen)) {
			if (body[vs] != '[')
				return -1;
			*arr_start = vs;
			*arr_end = ve - 1;
			return 0;
		}
		i = ve;
		while (i < e && json_is_ws(body[i]))
			i++;
		if (i >= e || body[i] != ',')
			return -1;	/* closed object: no such member */
		i++;
	}
}

/* Make an oversized 2xx usage reply fit the agentfs reply cap by dropping
 * whole rows from the tail of its top-level "recent" array. The document
 * is cut only at a row boundary — the bytes up to the end of the last
 * kept row, then the closing bracket and everything after it — so it stays
 * the same JSON object with a shorter array; nothing is ever cut inside a
 * row or inside JSON syntax. res->body is shortened in place. It is left
 * untouched when it already fits, has no such array, is malformed, or
 * stays too large even with an empty array; shape_reply() then reports
 * agentfs_limit for it. */
static void usage_trim_recent(struct fwd_result *res, size_t cap)
{
	size_t len = res->body_len, budget = cap - 1, arr_start, arr_end;
	size_t *ends = NULL, n = 0, acap = 0, i, suffix_len, keep, cut;
	char *b = res->body;

	if (!b)
		return;
	/* room shape_reply() needs to splice gateway_req_id into the object */
	if (res->req_id[0])
		budget -= strlen(",\"gateway_req_id\":\"\"") + strlen(res->req_id);
	if (len <= budget)
		return;
	if (json_find_array(b, len, USAGE_RECENT_KEY, &arr_start, &arr_end) < 0)
		return;
	suffix_len = len - arr_end;	/* ']' and the rest of the document */
	i = arr_start + 1;
	for (;;) {
		size_t ve;

		while (i < arr_end && json_is_ws(b[i]))
			i++;
		if (i >= arr_end)
			break;		/* last row recorded */
		ve = json_skip_value(b, arr_end, i);
		if (ve == (size_t)-1)
			goto out;	/* malformed row: leave the body alone */
		i = ve;
		while (i < arr_end && json_is_ws(b[i]))
			i++;
		if (i < arr_end && b[i] != ',')
			goto out;
		if (n == acap) {
			size_t *ne;

			acap = acap ? acap * 2 : 64;
			ne = realloc(ends, acap * sizeof(*ends));
			if (!ne)
				goto out;
			ends = ne;
		}
		ends[n++] = i;	/* end of the row: its comma, or the bracket */
		if (i >= arr_end)
			break;
		i++;			/* past the comma */
	}
	/* longest prefix of rows whose document still fits the budget */
	keep = n;
	while (keep > 0 && ends[keep - 1] + suffix_len > budget)
		keep--;
	cut = keep ? ends[keep - 1] : arr_start + 1;
	if (cut + suffix_len > budget)
		goto out;	/* not even an empty array fits */
	memmove(b + cut, b + arr_end, suffix_len);
	res->body_len = cut + suffix_len;
	b[res->body_len] = '\0';
out:
	free(ends);
}

/* ------------------------------------------------------------------ */
/* skill handlers                                                      */

static int skill_models(char *out, size_t cap, const char *payload,
			size_t plen, unsigned long long aid)
{
	struct fwd_result res;
	int n;

	(void)payload;
	(void)plen;
	gw_call("GET", "/v1/models", NULL, NULL, 0, aid, &res);
	n = shape_reply(&res, out, cap);
	fwd_result_free(&res);
	return n;
}

static int skill_chat(char *out, size_t cap, const char *payload,
		      size_t plen, unsigned long long aid)
{
	struct fwd_result res;
	size_t s = 0, e = plen;
	int n;

	while (s < e && (payload[s] == ' ' || payload[s] == '\t' ||
			 payload[s] == '\r' || payload[s] == '\n'))
		s++;
	if (s == e || payload[s] != '{') {
		return snprintfc(out, cap,
				 "{\"error\":{\"type\":\"invalid_request\","
				 "\"message\":\"chat payload must be an OpenAI "
				 "chat/completions JSON request body\"},"
				 "\"gateway_status\":0}");
	}
	gw_call("POST", "/v1/chat/completions", CHAT_CTYPE,
		payload, plen, aid, &res);
	n = shape_reply(&res, out, cap);
	fwd_result_free(&res);
	return n;
}

static int skill_usage(char *out, size_t cap, const char *payload,
		       size_t plen, unsigned long long aid)
{
	struct fwd_result res;
	int n;

	(void)payload;
	(void)plen;
	gw_call("GET", "/internal/usage?recent=" USAGE_RECENT_ROWS, NULL, NULL,
		0, aid, &res);
	if (res.status >= 200 && res.status < 300)
		usage_trim_recent(&res, cap);
	n = shape_reply(&res, out, cap);
	fwd_result_free(&res);
	return n;
}

static int skill_health(char *out, size_t cap, const char *payload,
			size_t plen, unsigned long long aid)
{
	struct fwd_result res;
	int n;

	(void)payload;
	(void)plen;
	gw_call("GET", "/healthz", NULL, NULL, 0, aid, &res);
	n = shape_reply(&res, out, cap);
	fwd_result_free(&res);
	return n;
}

static struct skill_def skills[] = {
	{ "models", "{}", skill_models },
	{ "chat",
	  "{\"model\":\"string (gateway alias)\","
	  "\"messages\":\"array\",\"stream\":\"bool?\"}",
	  skill_chat },
	{ "usage",  "{}", skill_usage },
	{ "health", "{}", skill_health },
	{ NULL, NULL, NULL },
};

/* ------------------------------------------------------------------ */

/* main() and usage() are compiled out when sysagent_llm.c is #included
 * by test_fwd.c (SYSAGENT_LLM_NO_MAIN) — the test reuses the handlers
 * above against stub/live gateways without any kernel dependency. */
#ifndef SYSAGENT_LLM_NO_MAIN
static void usage(FILE *f)
{
	fprintf(f,
		"usage: sysagent_llm [--llmgw http://127.0.0.1:8484] "
		"[--token-file %s]\n"
		"\n"
		"Registers the ACB agent \"%s\" (skills: models, chat, usage, "
		"health) and\n"
		"forwards each agentfs skill invoke to the local llmgw daemon "
		"over HTTP.\n"
		"The gateway base URL must be loopback; the caller AID from "
		"agentfs is\n"
		"forwarded as the x-kln-aid header.\n",
		DEFAULT_TOKEN_FILE, AGENT_NAME);
}

int main(int argc, char **argv)
{
	const char *base = DEFAULT_LLMGW;
	const char *token_file = DEFAULT_TOKEN_FILE;
	char out[ACB_REQ_MAX];
	struct pollfd pfd;
	int afd, i;

	for (i = 1; i < argc; i++) {
		if (!strcmp(argv[i], "--llmgw") && i + 1 < argc)
			base = argv[++i];
		else if (!strcmp(argv[i], "--token-file") && i + 1 < argc)
			token_file = argv[++i];
		else if (!strcmp(argv[i], "-h") || !strcmp(argv[i], "--help")) {
			usage(stdout);
			return 0;
		} else {
			fprintf(stderr, "unknown argument: %s\n\n", argv[i]);
			usage(stderr);
			return 1;
		}
	}
	if (gw_parse_base(base) < 0)
		return 1;
	snprintf(gw.token_file, sizeof(gw.token_file), "%s", token_file);

	signal(SIGPIPE, SIG_IGN);	/* sockets must not kill the agent */

	afd = agent_create(AGENT_NAME, ACB_CLASS_SYS);
	if (afd < 0) {
		perror("agent_create");
		return 1;
	}
	if (agent_attach(afd) < 0) {
		perror("agent_attach");
		return 1;
	}
	/* every skill must be registered: a carrier that silently serves
	 * only some of them is a misconfigured agent, not a degraded one */
	for (i = 0; skills[i].name; i++)
		if (agent_add_skill(afd, skills[i].name, skills[i].schema) < 0) {
			fprintf(stderr, "[sysagent_llm] add_skill %s: %s\n",
				skills[i].name, strerror(errno));
			return 1;
		}

	token_ensure();	/* warm the cache; non-fatal when llmgwd is late */

	fprintf(stderr, "[sysagent_llm] %s serving %d skills -> http://%s:%d\n",
		AGENT_NAME, i, GW_HOST, gw.port);

	pfd.fd = afd;
	pfd.events = POLLIN;
	for (;;) {
		struct acb_recv r;

		/* a failing poll or a broken agent fd ends the carrier with a
		 * non-zero status, so the service manager's restart policy
		 * brings it back instead of leaving a dead agent behind */
		if (poll(&pfd, 1, -1) < 0) {
			if (errno == EINTR)
				continue;
			fprintf(stderr, "[sysagent_llm] poll: %s\n",
				strerror(errno));
			return 1;
		}
		if (pfd.revents & (POLLERR | POLLNVAL)) {
			fprintf(stderr,
				"[sysagent_llm] agent fd unusable (revents %#x)\n",
				(unsigned)pfd.revents);
			return 1;
		}
		while (agent_recv_request(afd, &r) == 0) {
			int n = -1;

			for (i = 0; skills[i].name; i++)
				if (!strcmp(skills[i].name, r.skill)) {
					n = skills[i].fn(out, sizeof(out),
							r.buf, r.len,
							r.caller_aid);
					break;
				}
			if (n < 0) {
				char ebuf[ACB_SKILL_MAX * 6 + 8];

				json_escape(ebuf, sizeof(ebuf), r.skill,
					    strnlen(r.skill, ACB_SKILL_MAX));
				n = snprintfc(out, sizeof(out),
					      "{\"error\":{\"type\":"
					      "\"unknown_skill\",\"message\":"
					      "\"%s\"}}", ebuf);
			}
			if (agent_reply(afd, r.req_id, out,
					(__u32)n) < 0)
				fprintf(stderr,
					"[sysagent_llm] reply: %s\n",
					strerror(errno));
		}
		if (pfd.revents & POLLHUP)
			break;
	}
	return 0;
}
#endif /* !SYSAGENT_LLM_NO_MAIN */
