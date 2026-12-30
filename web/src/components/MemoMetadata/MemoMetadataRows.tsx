import { useMemo } from "react";
import { useNearViewport } from "@/hooks/useNearViewport";
import type { Location, Memo, MemoRelation } from "@/types/proto/api/memo_service_pb";
import { AttachmentRows, type AttachmentRowsProps } from "./Attachment/AttachmentListView";
import LocationDisplayView from "./Location/LocationDisplayView";
import { METADATA_ROW_LIST_CLASSES } from "./MetadataSection";
import RelationRows, { getRelationRowItems } from "./Relation/RelationRows";

interface MemoMetadataRowsProps extends AttachmentRowsProps {
  relations: MemoRelation[];
  memo: Memo;
  parentPage?: string;
  location?: Location;
}

/** Audio cards, documents, related memos and location share the metadata list. */
const MemoMetadataRows = ({ relations, memo, parentPage, location, ...rows }: MemoMetadataRowsProps) => {
  const { ref: viewportRef, isNearViewport } = useNearViewport<HTMLDivElement>();
  const relationItems = useMemo(() => getRelationRowItems(relations, memo.name), [relations, memo.name]);

  if (rows.audio.length === 0 && rows.docs.length === 0 && relationItems.length === 0 && !location) {
    return null;
  }

  return (
    <div ref={viewportRef} className={METADATA_ROW_LIST_CLASSES}>
      <AttachmentRows {...rows} memo={memo} />
      {relationItems.length > 0 && <RelationRows items={relationItems} parentPage={parentPage} enabled={isNearViewport} />}
      {location && <LocationDisplayView location={location} />}
    </div>
  );
};

export default MemoMetadataRows;
