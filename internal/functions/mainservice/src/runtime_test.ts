import { assert, assertEquals } from 'jsr:@std/assert@1'
import { runtimeErrors } from './runtime.ts'

// The runtime registers its error classes on Deno.errors; stock Deno lacks them, so the test
// installs stand-ins with the v1.80 names.
// deno-lint-ignore no-explicit-any
const errs = Deno.errors as any
const names = [
  'InvalidWorkerCreation',
  'WorkerUnavailable',
  'WorkerRequestCancelled',
  'WorkerResourceExhausted',
  'WorkerReclaimed',
]

Deno.test('the v1.80 runtime error classes map to the handler checks', () => {
  const made: Record<string, new (m: string) => Error> = {}
  for (const n of names) {
    made[n] = errs[n] = class extends Error {}
  }
  try {
    const r = runtimeErrors
    assert(r.isBootError(new made.InvalidWorkerCreation('x')))
    assert(r.isBootError(new made.WorkerUnavailable('x')))
    assert(r.isRequestCancelled(new made.WorkerRequestCancelled('x')))
    assert(r.isRequestCancelled(new made.WorkerResourceExhausted('x')))
    assert(r.isWorkerReclaimed(new made.WorkerReclaimed('x')))
    // Each class answers exactly one of the checks that decide a status.
    assertEquals(r.isRequestCancelled(new made.WorkerReclaimed('x')), false)
    assertEquals(r.isWorkerReclaimed(new made.WorkerResourceExhausted('x')), false)
    assertEquals(r.isBootError(new made.WorkerResourceExhausted('x')), false)
  } finally {
    for (const n of names) delete errs[n]
  }
})
