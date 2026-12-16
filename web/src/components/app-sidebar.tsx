import { Link, NavLink, useLocation } from 'react-router-dom'
import {
  Activity,
  BarChart3,
  ChevronsUpDown,
  Clock,
  Coins,
  Cpu,
  FileText,
  Home,
  Languages,
  Moon,
  Settings as Gear,
  Sun,
  SunMedium,
  TagIcon,
} from 'lucide-react'
import { useEffect, useState, type ComponentType } from 'react'
import { postForm } from '@/lib/api'
import { Button } from '@/components/ui/button'
import { useI18n } from '@/lib/i18n'
import { useAppState } from '@/lib/app-state'
import { useTheme } from '@/components/theme-provider'
import { cn } from '@/lib/utils'
import { useLive } from '@/lib/live'
import { Badge } from '@/components/ui/badge'
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuBadge,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarMenuSub,
  SidebarMenuSubButton,
  SidebarMenuSubItem,
  useSidebar,
} from '@/components/ui/sidebar'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'

type NavItem = {
  to: string
  label: string
  icon: ComponentType<{ className?: string }>
  // Sub pages, shown indented below the item.
  children?: { to: string; label: string }[]
}
type NavGroup = { title: string; items: NavItem[] }

const NAV: NavGroup[] = [
  {
    title: 'Planner',
    items: [
      { to: '/', label: 'Overview', icon: Home },
      { to: '/plan', label: 'Plan', icon: FileText },
      { to: '/prices', label: 'Prices', icon: BarChart3 },
      { to: '/solar', label: 'Solar forecast', icon: Sun },
      { to: '/savings', label: 'Savings', icon: Coins },
    ],
  },
  {
    title: 'System',
    items: [
      { to: '/inverter', label: 'Inverter', icon: Cpu, children: [{ to: '/inverter/settings', label: 'Settings' }] },
      { to: '/log', label: 'Log', icon: Clock },
      { to: '/health', label: 'Health', icon: Activity },
      { to: '/settings', label: 'Settings', icon: Gear },
    ],
  },
]

const DOT: Record<string, string> = {
  ok: 'bg-emerald-500',
  late: 'bg-yellow-500',
  failed: 'bg-red-500',
}
const DOT_TITLE: Record<string, string> = {
  ok: 'all jobs healthy',
  late: 'a job is late',
  failed: 'a job failed',
}

export function AppSidebar() {
  const { t, lang, setLang } = useI18n()
  const { app, refresh } = useAppState()
  const [resetting, setResetting] = useState(false)
  const { theme, setTheme } = useTheme()
  const { isMobile, setOpenMobile } = useSidebar()
  const { pathname } = useLocation()
  const health = app?.HealthState
  const liveState = useLive().state
  // The inverter's work mode ("Load first" etc.) sits under the title, where
  // the Overview's status tiles used to show it; when the inverter is not
  // operating normally its machine status ("Fault", "Standby") shows instead.
  // It travels on /api/app: the live feed carries numbers only, and the mode
  // is a string value.
  const mode = app?.DeviceMode ? t(app.DeviceMode) : undefined

  // On a phone the sidebar is a drawer over the page: close it once a link has
  // been followed, otherwise it keeps covering the page that was just opened.
  useEffect(() => {
    setOpenMobile(false)
  }, [pathname, setOpenMobile])

  return (
    <Sidebar variant="inset">
      <SidebarHeader>
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton size="lg" render={<Link to="/" />}>
              <div className="bg-sidebar-primary text-sidebar-primary-foreground flex aspect-square size-8 items-center justify-center rounded-lg">
                <SunMedium className="size-4" />
              </div>
              <div className="grid flex-1 text-left text-sm leading-tight">
                <span className="truncate font-semibold">{t('Solar Planner')}</span>
                {mode ? <span className="text-muted-foreground truncate text-xs">{mode}</span> : null}
              </div>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarHeader>

      <SidebarContent>
        {NAV.map((group) => (
          <SidebarGroup key={group.title}>
            <SidebarGroupLabel>{t(group.title)}</SidebarGroupLabel>
            <SidebarGroupContent>
              <SidebarMenu>
                {/* The Car page only with the charger and the car configured. */}
                {group.items.map((item) => {
                  const Icon = item.icon
                  const showDot = item.to === '/health' && health && DOT[health]
                  return (
                    <SidebarMenuItem key={item.to}>
                      <SidebarMenuButton render={<NavLink to={item.to} end={item.to === '/' || !!item.children} />}>
                        <Icon />
                        <span>{t(item.label)}</span>
                        {showDot ? (
                          <span
                            className={cn('ml-auto size-2 rounded-full', DOT[health])}
                            title={t(DOT_TITLE[health] ?? '')}
                          />
                        ) : null}
                      </SidebarMenuButton>
                      {item.to === '/' ? (
                        <SidebarMenuBadge className="right-2">
                          <Badge
                            variant={liveState === 'live' ? 'default' : liveState === 'error' ? 'destructive' : 'secondary'}
                            className={cn(liveState === 'live' && 'bg-emerald-600 hover:bg-emerald-600')}
                          >
                            {t('live')}
                          </Badge>
                        </SidebarMenuBadge>
                      ) : null}
                      {item.children ? (
                        <SidebarMenuSub>
                          {item.children.map((sub) => (
                            <SidebarMenuSubItem key={sub.to}>
                              <SidebarMenuSubButton render={<NavLink to={sub.to} />} isActive={pathname === sub.to}>
                                <span>{t(sub.label)}</span>
                              </SidebarMenuSubButton>
                            </SidebarMenuSubItem>
                          ))}
                        </SidebarMenuSub>
                      ) : null}
                    </SidebarMenuItem>
                  )
                })}
              </SidebarMenu>
            </SidebarGroupContent>
          </SidebarGroup>
        ))}
      </SidebarContent>

      <SidebarFooter>
        <SidebarMenu>
          {app?.Guard?.Tripped ? (
            <SidebarMenuItem>
              <SidebarMenuButton size="sm" tabIndex={-1} className="pointer-events-none text-red-500">
                <span className="truncate">
                  {t('Guard tripped (%.0f W)').replace('%.0f', String(Math.round(app.Guard.LastValueW)))}
                </span>
              </SidebarMenuButton>
              <div className="flex flex-col gap-1 px-2 pb-1">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={resetting}
                  onClick={() => {
                    if (!confirm(t('Reset the overcurrent guard and resume the plan?'))) return
                    setResetting(true)
                    postForm('/guard/reset', {})
                      .catch((e: unknown) => alert(e instanceof Error ? e.message : String(e)))
                      .finally(() => {
                        setResetting(false)
                        refresh()
                      })
                  }}
                >
                  {t('Reset guard')}
                </Button>
                <span className="text-muted-foreground text-xs">
                  {t('Resumes the plan; trips again if the load is still too high.')}
                </span>
              </div>
            </SidebarMenuItem>
          ) : null}
          {app?.Car?.Active ? (
            <SidebarMenuItem>
              <SidebarMenuButton size="sm" tabIndex={-1} className="text-muted-foreground pointer-events-none">
                <span className="truncate">🚗 {t('Car charging')}</span>
              </SidebarMenuButton>
            </SidebarMenuItem>
          ) : null}
          {app?.Version ? (
            <SidebarMenuItem>
              <SidebarMenuButton
                size="sm"
                tabIndex={-1}
                title={t('Version')}
                className="pointer-events-none text-muted-foreground"
              >
                <TagIcon />
                <span>{/^\d+\.\d+\.\d+/.test(app.Version) ? `v${app.Version}` : app.Version}</span>
              </SidebarMenuButton>
            </SidebarMenuItem>
          ) : null}
        </SidebarMenu>
        <SidebarMenu>
          <SidebarMenuItem>
            <DropdownMenu>
              <DropdownMenuTrigger
                render={
                  <SidebarMenuButton
                    size="lg"
                    className="data-popup-open:bg-sidebar-accent data-popup-open:text-sidebar-accent-foreground"
                  />
                }
              >
                <div className="bg-sidebar-accent text-sidebar-accent-foreground flex aspect-square size-8 items-center justify-center rounded-lg">
                  {theme === 'dark' ? <Moon className="size-4" /> : <Sun className="size-4" />}
                </div>
                <div className="grid flex-1 text-left text-sm leading-tight">
                  <span className="truncate font-medium">{t('Theme')}</span>
                  <span className="text-muted-foreground truncate text-xs">
                    {t({ light: 'Light', dark: 'Dark', system: 'Follow system' }[theme])}
                  </span>
                </div>
                <ChevronsUpDown className="ml-auto size-4" />
              </DropdownMenuTrigger>
              <DropdownMenuContent
                className="w-(--anchor-width) min-w-56 rounded-lg"
                side={isMobile ? 'bottom' : 'right'}
                align="end"
                sideOffset={4}
              >
                <DropdownMenuRadioGroup value={theme} onValueChange={(v) => setTheme(v as 'light' | 'dark' | 'system')}>
                  <DropdownMenuRadioItem value="light">{t('Light')}</DropdownMenuRadioItem>
                  <DropdownMenuRadioItem value="dark">{t('Dark')}</DropdownMenuRadioItem>
                  <DropdownMenuRadioItem value="system">{t('Follow system')}</DropdownMenuRadioItem>
                </DropdownMenuRadioGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          </SidebarMenuItem>
          <SidebarMenuItem>
            <DropdownMenu>
              <DropdownMenuTrigger
                render={
                  <SidebarMenuButton
                    size="lg"
                    className="data-popup-open:bg-sidebar-accent data-popup-open:text-sidebar-accent-foreground"
                  />
                }
              >
                <div className="bg-sidebar-accent text-sidebar-accent-foreground flex aspect-square size-8 items-center justify-center rounded-lg">
                  <Languages className="size-4" />
                </div>
                <div className="grid flex-1 text-left text-sm leading-tight">
                  <span className="truncate font-medium">{t('Language')}</span>
                  <span className="text-muted-foreground truncate text-xs">{lang === 'da' ? t('Dansk') : t('English')}</span>
                </div>
                <ChevronsUpDown className="ml-auto size-4" />
              </DropdownMenuTrigger>
              <DropdownMenuContent
                className="w-(--anchor-width) min-w-56 rounded-lg"
                side={isMobile ? 'bottom' : 'right'}
                align="end"
                sideOffset={4}
              >
                <DropdownMenuRadioGroup value={lang} onValueChange={(v) => setLang(v)}>
                  <DropdownMenuRadioItem value="en">{t('English')}</DropdownMenuRadioItem>
                  <DropdownMenuRadioItem value="da">{t('Dansk')}</DropdownMenuRadioItem>
                </DropdownMenuRadioGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarFooter>
    </Sidebar>
  )
}
