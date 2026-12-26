#include "buffer.h"
#include <stdlib.h>
#include <string.h>

/* Create a buffer with the given capacity. */
buffer_t *buffer_create(size_t cap) {
    buffer_t *b = malloc(sizeof(*b));
    if (!b) return NULL;
    b->cap = BUF_MAX(cap, BUF_MIN_CAP);
    b->data = malloc(b->cap);
    if (!b->data) { free(b); return NULL; }
    b->len = 0;
    return b;
}

static int grow(buffer_t *b, size_t need) {
    while (b->cap < need) b->cap *= 2;
    char *p = realloc(b->data, b->cap);
    if (!p) goto fail;
    b->data = p;
    return 0;
fail:
    return -1;
}

int buffer_append(buffer_t *b, const char *src, size_t n) {
    if (b->len + n > b->cap && grow(b, b->len + n) != 0) return -1;
    memcpy(b->data + b->len, src, n);
    b->len += n;
    return 0;
}

void buffer_free(buffer_t *b) { free(b->data); free(b); }

int main(void) {
    buffer_t *b = buffer_create(4);
    buffer_append(b, "hi", 2);
    buffer_free(b);
    return 0;
}
