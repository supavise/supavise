// The adapter between the handler and the Edge Runtime's user-worker API
// (EdgeRuntime.userWorkers, types/global.d.ts of supabase/edge-runtime v1.80.x).
// Only this file touches the global EdgeRuntime object.

import type { Runtime, RuntimeErrors, WorkerOptions } from './types.ts'

// The error classes exist only inside the runtime; stock Deno lacks them.
// deno-lint-ignore no-explicit-any
const errs = Deno.errors as any

const is = (...names: string[]) => (e: unknown): boolean =>
  names.some((name) => typeof errs[name] === 'function' && e instanceof errs[name])

export const runtimeErrors: RuntimeErrors = {
  // InvalidWorkerCreation: the module failed to evaluate. WorkerUnavailable (v1.80): no worker was
  // produced, because creation timed out or the pool dropped the request; the module never ran.
  isBootError: is('InvalidWorkerCreation', 'WorkerUnavailable'),
  // WorkerRequestCancelled: the supervisor cancelled the request and recorded no reason.
  // WorkerResourceExhausted (v1.80): the worker used up its CPU, memory or wall-clock budget, which
  // before v1.80 also arrived as WorkerRequestCancelled.
  isRequestCancelled: is('WorkerRequestCancelled', 'WorkerResourceExhausted'),
  // WorkerReclaimed (v1.80): the host stopped the worker (early drop, shutdown, termination request)
  // while it served the request.
  isWorkerReclaimed: is('WorkerReclaimed'),
  isIdleTimeout: is('WorkerRequestIdleTimeout'),
  isAlreadyRetired: is('WorkerAlreadyRetired'),
  isInvalidResponse: is('InvalidWorkerResponse'),
}

export function edgeRuntime(): Runtime {
  // deno-lint-ignore no-explicit-any
  const rt = (globalThis as any).EdgeRuntime
  return {
    createWorker: (options: WorkerOptions) => rt.userWorkers.create(options),
    applyTag: (src, dest) => rt.applySupabaseTag(src, dest),
    errors: runtimeErrors,
  }
}
