import React from 'react'
import ReactDOM from 'react-dom/client'
import { BrowserRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { App } from './App'

const queryClient = new QueryClient()

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    <QueryClientProvider client={queryClient}>
      {/*
        BrowserRouter, not HashRouter: real paths, so a link to
        /deliveries can be pasted into an incident channel and a reload
        stays on the page. That requires the server to answer any
        extension-less unknown path with index.html — it does, via
        internal/ui/spa.go, and the two are a pair. Switching this to a
        hash router without removing that fallback (or the reverse)
        gives a dashboard whose deep links 404 only after a deploy.
      */}
      <BrowserRouter>
        <App />
      </BrowserRouter>
    </QueryClientProvider>
  </React.StrictMode>,
)
