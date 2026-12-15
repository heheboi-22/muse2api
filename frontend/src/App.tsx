import { BrowserRouter, Navigate, Route, Routes } from 'react-router-dom';
import { AppThemeProvider } from './lib/theme';
import { AuthProvider } from './lib/auth';
import { ToastProvider } from './components/Toast';
import { AppShell } from './components/AppShell';
import { AccountsPage } from './pages/AccountsPage';
import { WebhooksPage } from './pages/WebhooksPage';
import { TasksPage } from './pages/TasksPage';
import { MediaPage } from './pages/MediaPage';
import { PlaygroundPage } from './pages/PlaygroundPage';
import { CookieHelperPage } from './pages/CookieHelperPage';
import { DocsPage } from './pages/DocsPage';
import { SettingsPage } from './pages/SettingsPage';

export function App() {
  return (
    <AppThemeProvider>
      <AuthProvider>
        <ToastProvider>
          <BrowserRouter>
            <Routes>
              <Route element={<AppShell />}>
                <Route path="/" element={<Navigate to="/accounts" replace />} />
                <Route path="/accounts" element={<AccountsPage />} />
                <Route path="/webhooks" element={<WebhooksPage />} />
                <Route path="/tasks" element={<TasksPage />} />
                <Route path="/media" element={<MediaPage />} />
                <Route path="/playground" element={<PlaygroundPage />} />
                <Route path="/cookie-helper" element={<CookieHelperPage />} />
                <Route path="/docs" element={<DocsPage />} />
                <Route path="/settings" element={<SettingsPage />} />
                <Route path="*" element={<Navigate to="/accounts" replace />} />
              </Route>
            </Routes>
          </BrowserRouter>
        </ToastProvider>
      </AuthProvider>
    </AppThemeProvider>
  );
}
