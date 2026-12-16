import { afterEach } from 'vitest'
import { cleanup } from '@testing-library/react'

// Testing Library only unmounts between tests by itself when Vitest globals
// are on; they are off here, so every test file gets the cleanup from this setup.
afterEach(() => cleanup())
