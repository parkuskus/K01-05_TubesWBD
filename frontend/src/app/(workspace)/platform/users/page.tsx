import type { Metadata } from "next";
import { UsersWorkspace } from "@/components/users-workspace";

export const metadata: Metadata = { title: "Pengguna" };

export default function UsersPage() {
  return <UsersWorkspace />;
}
