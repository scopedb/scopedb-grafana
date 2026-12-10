export interface CatalogItem {
  name: string;
  comment?: string | null;
}
export interface CatalogColumn extends CatalogItem {
  data_type: string;
}
export interface CatalogListResponse {
  items: CatalogItem[];
}
export interface TableSelection {
  database: string;
  schema: string;
  table: string;
  columns: CatalogColumn[];
  timeColumn: string;
}
