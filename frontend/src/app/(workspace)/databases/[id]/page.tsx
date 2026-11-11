import type { Metadata } from "next";
import { DatabaseViewer } from "@/components/database-viewer";

export const metadata: Metadata = { title: "Schema dan data" };

export default async function DatabasePage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <DatabaseViewer id={id} />;
}
