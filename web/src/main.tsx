import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { BrowserRouter } from 'react-router-dom'
import './index.css'
import './styles.css'
import App from './App'
import { I18nProvider } from './lib/i18n'
import { ThemeProvider } from './components/theme-provider'
import { TooltipProvider } from './components/ui/tooltip'
import { AppStateProvider } from './lib/app-state'

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <ThemeProvider defaultTheme="dark" storageKey="solar-planner-theme">
      <I18nProvider>
        <AppStateProvider>
          <TooltipProvider>
            <BrowserRouter>
              <App />
            </BrowserRouter>
          </TooltipProvider>
        </AppStateProvider>
      </I18nProvider>
    </ThemeProvider>
  </StrictMode>,
)
