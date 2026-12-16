import { Routes, Route } from 'react-router-dom'
import Layout from './components/Layout'
import Overview from './pages/Overview'
import Plan from './pages/Plan'
import Prices from './pages/Prices'
import Solar from './pages/Solar'
import Savings from './pages/Savings'
import Inverter from './pages/Inverter'
import InverterSettings from './pages/InverterSettings'
import Log from './pages/Log'
import Health from './pages/Health'
import Settings from './pages/Settings'
import { Toaster } from './components/ui/toast'

export default function App() {
  return (
    <>
      <Routes>
        <Route element={<Layout />}>
          <Route path="/" element={<Overview />} />
          <Route path="/plan" element={<Plan />} />
          <Route path="/prices" element={<Prices />} />
          <Route path="/solar" element={<Solar />} />
          <Route path="/savings" element={<Savings />} />
          <Route path="/inverter" element={<Inverter />} />
          <Route path="/inverter/settings" element={<InverterSettings />} />
          <Route path="/log" element={<Log />} />
          <Route path="/health" element={<Health />} />
          <Route path="/settings" element={<Settings />} />
          <Route path="*" element={<Overview />} />
        </Route>
      </Routes>
      <Toaster />
    </>
  )
}
