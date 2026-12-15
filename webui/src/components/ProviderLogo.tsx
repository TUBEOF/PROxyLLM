import { IconBoxes } from '../icons';

// The mark a provider card renders: the uploaded image when the provider has
// one (served by the authenticated logo route), else the operator's text logo,
// else the console's default provider icon. Decorative — the card names the
// provider next to it.
export default function ProviderLogo({
  id,
  image,
  logo,
}: {
  id: string;
  image: string;
  logo: string;
}) {
  return (
    <span className="provider-logo" aria-hidden="true">
      {image !== '' ? (
        <img src={providerLogoUrl(id, image)} alt="" />
      ) : logo !== '' ? (
        logo
      ) : (
        <IconBoxes width="16" height="16" />
      )}
    </span>
  );
}

// providerLogoUrl names the authenticated route that serves the image. The
// reference is part of the URL so a replaced image is a new request.
export function providerLogoUrl(id: string, image: string): string {
  return `/api/admin/custom-providers/${encodeURIComponent(id)}/logo?v=${encodeURIComponent(image)}`;
}
