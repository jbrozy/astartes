#ifndef BUFFER_H
#define BUFFER_H
#include <stddef.h>

/* A growable byte buffer. */
typedef struct {
    char *data;
    size_t len;
    size_t cap;
} buffer_t;

/* Callback invoked on flush. */
typedef void (*flush_fn)(buffer_t *buf, void *ctx);

#define BUF_MIN_CAP 16
#define BUF_MAX(a, b) ((a) > (b) ? (a) : (b))

/* Create a buffer with the given capacity. */
buffer_t *buffer_create(size_t cap);
void buffer_free(buffer_t *b);
int buffer_append(buffer_t *b, const char *src, size_t n);
#endif
