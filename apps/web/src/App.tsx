import { ReviewPage } from './review/ReviewPage.tsx';
import { ExportPage } from './exports/ExportPage.tsx';
import { BillingPage } from './settings/BillingPage.tsx';
import { KeysPage } from './settings/KeysPage.tsx';
import { CompanyPage } from './company/CompanyPage.tsx';
import { EnrichPage } from './enrich/EnrichPage.tsx';
import { DiscoverPage } from './discovery/DiscoverPage.tsx';
import { BuyBoxListPage } from './buybox/BuyBoxListPage.tsx';
import { BuyBoxFormPage } from './buybox/BuyBoxFormPage.tsx';
import { BuyBoxDetailPage } from './buybox/BuyBoxDetailPage.tsx';
import { Navigate, Route, Routes } from 'react-router';
import { AuthProvider, RequireAuth } from './auth/AuthContext.tsx';
import { LoginPage } from './auth/LoginPage.tsx';
import { ForgotPage, ResetPage, VerifyPage } from './auth/AccountPages.tsx';
import { SignupPage } from './auth/SignupPage.tsx';
import { Layout } from './ui/Layout.tsx';
export function App() {
  return <AuthProvider><Routes>
    <Route path="/login" element={<LoginPage/>}/><Route path="/signup" element={<SignupPage/>}/>
    <Route path="/forgot" element={<ForgotPage/>}/>
    <Route path="/reset" element={<ResetPage/>}/>
    <Route path="/verify" element={<VerifyPage/>}/>
    <Route element={<RequireAuth><Layout/></RequireAuth>}>
      <Route index element={<Navigate to="/buy-boxes" replace/>}/>
      <Route path="/buy-boxes" element={<BuyBoxListPage/>}/><Route path="/buy-boxes/new" element={<BuyBoxFormPage/>}/><Route path="/buy-boxes/:id" element={<BuyBoxDetailPage/>}/>
      <Route path="/buy-boxes/:id/discover" element={<DiscoverPage/>}/>
      <Route path="/buy-boxes/:id/enrich" element={<EnrichPage/>}/><Route path="/companies/:id" element={<CompanyPage/>}/><Route path="/review" element={<ReviewPage/>}/><Route path="/exports" element={<ExportPage/>}/><Route path="/settings/keys" element={<KeysPage/>}/>
      <Route path="/settings/billing" element={<BillingPage/>}/><Route path="*" element={<h1>Not found</h1>}/>
    </Route>
  </Routes></AuthProvider>;
}
