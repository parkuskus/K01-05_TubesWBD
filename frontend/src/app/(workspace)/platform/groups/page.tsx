import type { Metadata } from "next";
import { GroupsWorkspace } from "@/components/groups-workspace";

export const metadata: Metadata = { title: "Grup" };

export default function GroupsPage() {
  return <GroupsWorkspace />;
}
