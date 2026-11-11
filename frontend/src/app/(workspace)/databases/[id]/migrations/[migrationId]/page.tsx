import type { Metadata } from "next";
import { MigrationEditor } from "@/components/migration-editor";

export const metadata: Metadata = { title: "Detail migration" };

export default async function MigrationPage({
  params,
}: {
  params: Promise<{ id: string; migrationId: string }>;
}) {
  const { id, migrationId } = await params;
  return <MigrationEditor id={id} migrationId={migrationId} />;
}
