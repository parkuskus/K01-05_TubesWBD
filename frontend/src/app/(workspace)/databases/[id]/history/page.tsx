import type { Metadata } from "next";
import { HistoryWorkspace } from "@/components/history-workspace";

export const metadata: Metadata = { title: "History migration" };

export default async function HistoryPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <HistoryWorkspace id={id} />;
}
