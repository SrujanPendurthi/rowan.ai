import { Navigate, Route, Routes } from 'react-router';
import { AuthProvider, RequireAuth } from './auth/AuthContext.tsx';
import { LoginPage } from './auth/LoginPage.tsx';
import { SignupPage } from './auth/SignupPage.tsx';
import { Layout } from './ui/Layout.tsx';
export function App() {
  return <AuthProvider><Routes>
    <Route path="/login" element={<LoginPage/>}/><Route path="/signup" element={<SignupPage/>}/>
    <Route element={<RequireAuth><Layout/></RequireAuth>}>
      <Route index element={<Navigate to="/buy-boxes" replace/>}/>
      <Route path="/buy-boxes" element={<h1>Buy-Boxes</h1>}/>
      <Route path="*" element={<h1>Not found</h1>}/>
    </Route>
  </Routes></AuthProvider>;
}
