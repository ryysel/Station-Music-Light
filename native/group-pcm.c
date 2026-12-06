/* Clocked group output. Uses the same default PCM and volume path as aplay.
 * Measure this client's queued frames, not the shared dmix hardware counter.
 * stdin is stereo S16LE/48 kHz. No new firmware service or mixer control. */
#include <alsa/asoundlib.h>
#include <errno.h>
#include <inttypes.h>
#include <stdint.h>
#include <stdio.h>
#include <signal.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define RATE 48000
#define BLOCK 480
#define MAX_STEP 4

typedef struct { int16_t ch[2]; } frame;

static volatile sig_atomic_t stopping;
static void stop_requested(int signal_number) {
    (void)signal_number;
    stopping = 1;
}

static int64_t monotonic_ns(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) < 0) exit(1);
    return (int64_t)ts.tv_sec * 1000000000 + ts.tv_nsec;
}

static int pump(snd_pcm_t *pcm, int64_t start) {
    frame input[BLOCK + MAX_STEP], out[BLOCK];
    const frame silence[BLOCK] = {0};
    int started = 0, lock_samples = 0;
    int64_t source = 0, next_log = RATE;
    double filtered = 0;
    for (;;) {
        if (stopping) return -ECANCELED;
        if (started) {
            int next = fgetc(stdin);
            if (next == EOF) {
                if (stopping) return -ECANCELED;
                if (ferror(stdin)) return -EIO;
                break;
            }
            if (ungetc(next, stdin) == EOF) return -EIO;
        }
        snd_pcm_sframes_t avail, delay;
        int rc = snd_pcm_avail_delay(pcm, &avail, &delay);
        if (rc < 0) return rc;
        if (snd_pcm_state(pcm) == SND_PCM_STATE_PREPARED && avail > 0 && avail < BLOCK) {
            snd_pcm_sframes_t n = snd_pcm_writei(pcm, silence, avail);
            if (n <= 0) return n < 0 ? (int)n : -EIO;
            continue;
        }
        if (avail < BLOCK) {
            rc = snd_pcm_wait(pcm, 500);
            if (rc <= 0) return rc < 0 ? rc : -ETIMEDOUT;
            continue;
        }
        if (delay < 0 || delay > RATE / 2) return -EPIPE;
        int64_t ns = monotonic_ns() - start;
        int64_t expected = ns * RATE / 1000000000 + delay;
        if (!started && expected < 0) {
            int count = expected <= -BLOCK ? BLOCK : (int)-expected;
            snd_pcm_sframes_t n = snd_pcm_writei(pcm, silence, count);
            if (n <= 0) return n < 0 ? (int)n : -EIO;
            continue;
        }
        if (!started && (expected > RATE / 20 || snd_pcm_state(pcm) != SND_PCM_STATE_RUNNING)) return -ETIME;
        started = 1;
        /* Independent oscillators can drift even after a perfect first frame.
         * Average period-boundary jitter; change up to four frames per block
         * by interpolation rather than inserting a sudden click or a pause. */
        double error = (double)(expected - source);
        filtered += (error - filtered) * 0.02;
        if (++lock_samples > 200 && (filtered > RATE / 8 || filtered < -RATE / 8)) return -ETIME;
        int step = (int)(filtered / 96.0);
        if (step > MAX_STEP) step = MAX_STEP;
        if (step < -MAX_STEP) step = -MAX_STEP;
        int need = BLOCK + step;
        size_t got = fread(input, sizeof(frame), need, stdin);
        if (stopping) return -ECANCELED;
        if (ferror(stdin)) return -EIO;
        if (got == 0) break;
        int count = got == (size_t)need ? BLOCK : (int)got;
        const frame *samples = input;
        if (count != (int)got) {
            for (int i = 0; i < count; ++i) {
                int phase = i * ((int)got - 1), ix = phase / (count - 1), frac = phase % (count - 1);
                int next = ix + (ix + 1 < (int)got);
                for (int c = 0; c < 2; ++c)
                    out[i].ch[c] = (input[ix].ch[c] * (count - 1 - frac) + input[next].ch[c] * frac) / (count - 1);
            }
            samples = out;
        }
        for (int off = 0; off < count;) {
            snd_pcm_sframes_t n = snd_pcm_writei(pcm, samples + off, count - off);
            if (n <= 0) return n < 0 ? (int)n : -EIO;
            off += (int)n;
        }
        if (source >= next_log) {
            fprintf(stderr, "Full Music: group clock at_ms=%" PRId64 " error_us=%.0f filtered_us=%.0f delay=%ld\n",
                    source * 1000 / RATE, error * 1000000 / RATE, filtered * 1000000 / RATE, (long)delay);
            next_log += 5 * RATE;
        }
        source += got;
        if (got < (size_t)need) break;
    }
    return snd_pcm_drain(pcm);
}

int main(int argc, char **argv) {
    if (argc != 2) return 2;
    char *end;
    int64_t start = strtoll(argv[1], &end, 10), remaining = start - monotonic_ns();
    if (*end || remaining < 50000000 || remaining > 3000000000LL) return 2;
    struct sigaction action = {0};
    action.sa_handler = stop_requested;
    sigemptyset(&action.sa_mask);
    if (sigaction(SIGTERM, &action, NULL) < 0 || sigaction(SIGINT, &action, NULL) < 0) return 1;
    snd_pcm_t *pcm;
    int rc = snd_pcm_open(&pcm, "default", SND_PCM_STREAM_PLAYBACK, 0);
    if (rc >= 0) {
        rc = snd_pcm_set_params(pcm, SND_PCM_FORMAT_S16_LE, SND_PCM_ACCESS_RW_INTERLEAVED, 2, RATE, 1, 120000);
        if (rc >= 0) rc = pump(pcm, start);
        if (rc < 0) snd_pcm_drop(pcm);
        snd_pcm_close(pcm);
    }
    if (rc < 0 && !stopping) fprintf(stderr, "Full Music: group PCM: %s\n", snd_strerror(rc));
    return rc < 0;
}
