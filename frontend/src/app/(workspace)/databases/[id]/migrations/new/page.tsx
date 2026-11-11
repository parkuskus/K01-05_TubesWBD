import type { Metadata } from "next";
import { MigrationEditor } from "@/components/migration-editor";

export const metadata: Metadata = { title: "Migration baru" };

export default async function NewMigrationPage({ params }: { params: Promise<{ id: string }> }) {
  const { id } = await params;
  return <MigrationEditor id={id} />;
}
