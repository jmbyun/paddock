FROM nginx:1.29-alpine

COPY site/nginx.conf /etc/nginx/conf.d/default.conf
COPY site/public/ /usr/share/nginx/html/
COPY site/downloads/ /usr/share/nginx/html/downloads/

