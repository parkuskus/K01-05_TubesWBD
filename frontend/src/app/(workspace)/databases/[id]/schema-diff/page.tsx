import type { Metadata } from "next";
import { SchemaDiffWorkspace } from "@/components/schema-diff-workspace";

export const metadata: Metadata = { title: "Schema diff" };

export default async function SchemaDiffPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <SchemaDiffWorkspace id={id} />;
}
