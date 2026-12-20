import { QueryClient, QueryClientContext, QueryClientProvider } from "@tanstack/react-query";
import { useContext, useState, type ReactNode } from "react";

export function createAppQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: {
        retry: false,
        refetchOnWindowFocus: false,
        staleTime: 30_000,
      },
      mutations: {
        retry: false,
      },
    },
  });
}

/**
 * Provides a fresh QueryClient when a panel is rendered standalone (for example in unit tests),
 * and reuses the app's shared QueryClient when already inside `<QueryClientProvider>`.
 */
export function EnsureQueryClient({ children }: { children: ReactNode }) {
  const existing = useContext(QueryClientContext);
  const [local] = useState(() => (existing ? null : createAppQueryClient()));
  if (existing || !local) return <>{children}</>;
  return <QueryClientProvider client={local}>{children}</QueryClientProvider>;
}
