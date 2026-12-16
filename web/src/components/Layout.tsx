import { Outlet } from 'react-router-dom'
import { useI18n } from '@/lib/i18n'
import { AIChatButton } from './AIChatButton'
import { AppSidebar } from './app-sidebar'
import { SidebarInset, SidebarProvider, SidebarTrigger } from '@/components/ui/sidebar'

export default function Layout() {
  const { t } = useI18n()

  return (
    <SidebarProvider
      style={
        {
          '--sidebar-width': 'calc(var(--spacing) * 72)',
          '--header-height': 'calc(var(--spacing) * 12)',
        } as React.CSSProperties
      }
    >
      <AppSidebar />
      <SidebarInset>
        <header className="bg-background sticky top-0 z-10 flex h-12 shrink-0 items-center gap-2 border-b px-4 md:rounded-t-xl">
          <SidebarTrigger />
          <span className="font-medium md:hidden">{t('Solar Planner')}</span>
        </header>
        <main className="min-w-0 flex-1 p-4 md:p-6">
          <Outlet />
        </main>
      </SidebarInset>
      <AIChatButton />
    </SidebarProvider>
  )
}
