#ifndef FLONG_H
#define FLONG_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

enum { FLONG_ANSWERED = 0, FLONG_REFUSED = 1, FLONG_FAILED = 2 };

typedef struct {
    char *text;
    size_t length;
    int32_t status;
} flong_outcome;

flong_outcome flong_run(const char *request, size_t length);
void flong_free(flong_outcome outcome);

#ifdef __cplusplus
}
#endif

#endif
