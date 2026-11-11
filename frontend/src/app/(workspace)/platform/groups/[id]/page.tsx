import type { Metadata } from "next";
import { GroupWorkspace } from "@/components/groups-workspace";

export const metadata: Metadata = { title: "Detail grup" };

export default async function GroupPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <GroupWorkspace id={id} />;
}
