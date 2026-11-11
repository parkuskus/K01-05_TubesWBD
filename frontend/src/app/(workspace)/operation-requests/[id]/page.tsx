import type { Metadata } from "next";
import { OperationWorkspace } from "@/components/operation-workspace";

export const metadata: Metadata = { title: "Review migration" };

export default async function OperationPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <OperationWorkspace key={id} id={id} />;
}
