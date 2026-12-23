import { QueryClientProvider } from "@tanstack/react-query";
import { RouterProvider } from "@tanstack/react-router";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { client } from "./api/client";
import "./index.css";
import { router } from "./router";
import { paint } from "./theme";

paint();
// Addresses without a slash are from the first pages of 3.0.
if (/^#\w/.test(location.hash)) location.replace(`#/${location.hash.slice(1)}`);
const root = document.getElementById("root");
if (!root) throw new Error("There is no #root to put the dashboard in");

createRoot(root).render(
  <StrictMode>
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
);
