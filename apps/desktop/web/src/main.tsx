import { createRoot } from 'react-dom/client'
import { App } from './app'
import { desktopBridge } from './bridge'

createRoot(document.getElementById('root')!).render(<App bridge={desktopBridge} />)
