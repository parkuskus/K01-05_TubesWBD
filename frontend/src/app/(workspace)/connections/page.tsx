import type { Metadata } from "next";
import { ConnectionsWorkspace } from "@/components/connections-workspace";

export const metadata: Metadata = { title: "Koneksi" };

export default function ConnectionsPage() {
  return <ConnectionsWorkspace />;
}
