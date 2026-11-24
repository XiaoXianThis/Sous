import { createContext, useContext } from 'react'
import type { SupervisorBinding, WorkspaceCapabilities } from './types'

/** The workspace supplies its capabilities after authentication. */
export const DirectWorkspaceContext = createContext<WorkspaceCapabilities | null>(null)
export const useDirectWorkspace = () => useContext(DirectWorkspaceContext)

export const SupervisorBindingContext = createContext<(binding: SupervisorBinding) => void>(() => {})
