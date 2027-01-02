// The billing provider serializes operations per customer and refuses a plan
// change while another one is running, which an organization created moments
// earlier reliably produces. The control plane waits a few seconds and then
// hands the wait back to us, so the flow keeps waiting rather than showing the
// redeemer a failure for something that clears on its own.

// RETRY_WINDOW_MS is how long the flow keeps trying before it gives up and
// says so. Long enough for a first attach to finish, short enough that nobody
// sits in front of a spinner wondering.
export const RETRY_WINDOW_MS = 60_000;

// RETRY_DELAYS_MS backs off rather than hammering: the provider's own message
// says a few seconds. The last value repeats until the window closes.
const RETRY_DELAYS_MS = [2000, 4000, 8000, 15_000];

// nextRetryDelay is how long to wait before attempt number `attempt` (zero
// based), or undefined when the window has no room left for another wait.
export function nextRetryDelay(
  attempt: number,
  elapsedMs: number,
  windowMs: number = RETRY_WINDOW_MS,
): number | undefined {
  if (attempt < 0 || elapsedMs < 0) {
    return undefined;
  }

  const delay =
    RETRY_DELAYS_MS.at(Math.min(attempt, RETRY_DELAYS_MS.length - 1)) ??
    RETRY_DELAYS_MS[0];

  // A retry that would land after the window is not worth making: the answer
  // would arrive after we have already given up.
  if (elapsedMs + delay > windowMs) {
    return undefined;
  }

  return delay;
}
