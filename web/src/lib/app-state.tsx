import { createContext, useCallback, useContext, useEffect, useState } from 'react'
import type { ReactNode } from 'react'
import { getJSON } from './api'
import type { AppState } from '../types/api'

type Ctx = { app?: AppState; refresh: () => void }
const AppStateContext = createContext<Ctx>({ refresh: () => {} })

export function AppStateProvider({ children }: { children: ReactNode }) {
  const [app, setApp] = useState<AppState>()

  const refresh = useCallback(() => {
    getJSON<AppState>('/app')
      .then(setApp)
      .catch(() => {})
  }, [])

  useEffect(() => {
    refresh()
    // Every 5 s: the charger and guard state the sidebar and the flow chart
    // show come from here (the backend reads Zaptec itself, so this is cheap).
    const id = setInterval(refresh, 5000)
    return () => clearInterval(id)
  }, [refresh])

  return <AppStateContext.Provider value={{ app, refresh }}>{children}</AppStateContext.Provider>
}

export function useAppState() {
  return useContext(AppStateContext)
}
